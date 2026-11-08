package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The speed scenarios (PLAN.md, phase 3): how fast files go up and come
// back, cold and warm, through every client, under the clouds' conditions;
// fio on the mounts; many clients at once.

// Count scales a count by the run's scale, to at least 1.
func (b *Bench) Count(n int) int { return max(1, int(math.Round(float64(n)*b.Scale))) }

// Size scales a size by the run's scale, to at least 64 KiB.
func (b *Bench) Size(n int64) int64 { return max(64<<10, int64(math.Round(float64(n)*b.Scale))) }

// Profiles are the clouds' conditions the speed scenarios run under, set
// on every cloud account. LAN is the speed topology's own.
var Profiles = map[string]map[string]any{
	"regional": {"latency": "50ms", "jitter": "10ms"},
	"far":      {"latency": "200ms", "jitter": "40ms"},
	"capped":   {"latency": "50ms", "jitter": "10ms", "up": "20Mbit", "down": "100Mbit"},
}

// UseProfile puts every cloud account under a profile's conditions until
// the scenario ends.
func (r *Run) UseProfile(name string) {
	r.T.Helper()
	c, ok := Profiles[name]
	if !ok {
		r.Fatalf("no cloud profile %q", name)
	}
	if err := r.B.ReplaceConditions(r.Ctx, "all", c); err != nil {
		r.Fatalf("setting the clouds' conditions: %v", err)
	}
	r.Res.Profile = name
	r.T.Cleanup(func() { r.B.ClearConditions(context.Background(), "all") })
}

// remote is the scenario's own folder of the share.
func (r *Run) remote(part string) string { return "speed/" + r.T.Name() + "/" + part }

// makeSet makes local files for the scenario.
func (r *Run) makeSet(name string, sizes map[string]int64) Set {
	r.T.Helper()
	s, err := MakeSet(r.Dir(name), sizes)
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	return s
}

// label joins a measure's parts.
func label(parts ...string) string {
	var p []string
	for _, s := range parts {
		if s != "" {
			p = append(p, s)
		}
	}
	return strings.Join(p, ", ")
}

// readBack reads a set back with a client, measured, and checks every
// byte.
func (r *Run) readBack(c Client, set Set, remote, what string) {
	r.T.Helper()
	dir := r.Dir(strings.NewReplacer(" ", "-", ",", "").Replace(what))
	defer os.RemoveAll(dir)
	r.Measure(what, len(set.Files), set.Bytes(), func() (Ops, error) {
		return c.Get(r.Ctx, Job{Local: dir, Remote: remote, Names: set.Names()})
	})
	if err := set.Verify(dir); err != nil {
		r.Fatalf("%s: %v", what, err)
	}
}

// LargeFile writes one large file with a client, sees how long until it is
// all in the clouds, then reads it back cold -- TritonDrive restarted with
// an empty cache, so it comes from the clouds -- and again warm, checking
// every byte of each read.
func (r *Run) LargeFile(c Client, size int64, prefix string) {
	r.T.Helper()
	set := r.makeSet("large", map[string]int64{"large.bin": size})
	remote := r.remote("large")
	r.Measure(label(prefix, "write"), 1, size, func() (Ops, error) {
		return c.Put(r.Ctx, Job{Local: set.Dir, Remote: remote, Names: set.Names()})
	})
	r.Settle(label(prefix, "all in the clouds after"))
	r.RestartCold()
	r.readBack(c, set, remote, label(prefix, "read cold"))
	r.readBack(c, set, remote, label(prefix, "read warm"))
	os.RemoveAll(set.Dir)
}

// SmallFiles is LargeFile for many small files: files a second each way,
// and how long until all of them are in the clouds, not only acknowledged.
func (r *Run) SmallFiles(c Client, count int, size int64, prefix string) {
	r.T.Helper()
	set := r.makeSet("small", Numbered(count, size))
	remote := r.remote("small")
	r.Measure(label(prefix, "write"), count, set.Bytes(), func() (Ops, error) {
		return c.Put(r.Ctx, Job{Local: set.Dir, Remote: remote, Names: set.Names()})
	})
	r.Settle(label(prefix, "all in the clouds after"))
	r.RestartCold()
	r.readBack(c, set, remote, label(prefix, "read cold"))
	r.readBack(c, set, remote, label(prefix, "read warm"))
}

// Reread reads small files on a client's mount, kept mounted, again and
// again, as an application reading the same files does: written over
// another client, read once, then three times more -- under NFSv4 read
// delegations, from the client's own cache without asking (ADR-0043). Then
// half of them are changed over the other client and all read once more,
// every byte checked: a client reading a changed file as it was fails it.
func (r *Run) Reread(c, writer Client, count int, size int64) {
	r.T.Helper()
	set := r.makeSet("reread", Numbered(count, size))
	remote := r.remote("reread")
	r.Measure("written over "+writer.Label(), count, set.Bytes(), func() (Ops, error) {
		return writer.Put(r.Ctx, Job{Local: set.Dir, Remote: remote, Names: set.Names()})
	})
	dir, unmount, err := c.Mount(r.Ctx)
	if err != nil {
		r.Fatalf("mounting: %v", err)
	}
	defer unmount()
	from := filepath.Join(dir, filepath.FromSlash(remote))
	read := func(what string, want Set) {
		r.T.Helper()
		out := r.Dir(strings.ReplaceAll(what, " ", "-"))
		defer os.RemoveAll(out)
		r.Measure(what, len(want.Files), want.Bytes(), func() (Ops, error) {
			return each(want.Names(), 0, func(n string) error {
				return copyFile(filepath.Join(from, n), filepath.Join(out, n))
			})
		})
		if err := want.Verify(out); err != nil {
			r.Fatalf("%s: %v", what, err)
		}
	}
	for _, what := range []string{"read", "read again", "read a third time", "read a fourth time"} {
		read(what, set)
	}
	half := r.makeSet("changed", Numbered(max(1, count/2), size))
	r.Measure("half changed over "+writer.Label(), len(half.Files), half.Bytes(), func() (Ops, error) {
		return writer.Put(r.Ctx, Job{Local: half.Dir, Remote: remote, Names: half.Names()})
	})
	now := Set{Files: append([]File(nil), half.Files...)}
	now.Files = append(now.Files, set.Files[len(half.Files):]...)
	read("read after the change", now)
}

// LargeFileSize and the small files' are the speed scenarios' sizes, before
// scaling.
const (
	LargeFileSize     = 1 << 30
	SmallFileCount    = 10000
	SmallFileSize     = 20 << 10
	ProfileSmallCount = 2000
	RereadCount       = 2000
	ManyFileSize      = 16 << 20
	ThumbFiles        = 300
	ThumbFileSize     = 3 << 20
	ThumbHead         = 64 << 10
	TreeFolders       = 100
	TreeFolderSize    = 1000
)

// CloudProfile writes and reads the large file and some small files with a
// client while every cloud account is under a profile's conditions.
func (r *Run) CloudProfile(c Client, profile string) {
	r.T.Helper()
	r.UseProfile(profile)
	r.LargeFile(c, r.B.Size(LargeFileSize), "large file")
	r.SmallFiles(c, r.B.Count(ProfileSmallCount), SmallFileSize, "small files")
}

// fioJobs are the fio jobs, one after another on one file: sequential
// writes and reads of 1 MiB, then random 4 KiB reads, and random reads
// and writes mixed 70/30, four jobs at once with 16 in flight each.
const fioJobs = `[global]
directory=%s
filename=fio.data
size=%d
runtime=%d
time_based=1
direct=1
ioengine=libaio
group_reporting=1

[seqwrite]
rw=write
bs=1m
iodepth=4

[seqread]
stonewall
rw=read
bs=1m
iodepth=4

[randread]
stonewall
rw=randread
bs=4k
iodepth=16
numjobs=4

[randrw]
stonewall
rw=randrw
rwmixread=70
bs=4k
iodepth=16
numjobs=4
`

// fioLabels name fio's jobs in the report.
var fioLabels = map[string]string{"seqwrite": "sequential, 1 MiB", "seqread": "sequential, 1 MiB",
	"randread": "random, 4 KiB", "randrw": "random 70/30, 4 KiB"}

// Fio runs the fio jobs on a client's mount, without the kernel's cache
// (direct I/O), and records fio's figures for each: MiB/s, IOPS and the
// completion latency's percentiles.
func (r *Run) Fio(c Client) {
	r.T.Helper()
	dir, unmount, err := c.Mount(r.Ctx)
	if err != nil {
		r.Fatalf("mounting: %v", err)
	}
	defer unmount()
	work := filepath.Join(dir, "speed", r.T.Name())
	if err := os.MkdirAll(work, 0o755); err != nil {
		r.Fatalf("%v", err)
	}
	runtime := max(5, int(math.Round(30*r.B.Scale)))
	job := filepath.Join(r.Dir("fio"), "jobs.fio")
	os.WriteFile(job, []byte(fmt.Sprintf(fioJobs, work, r.B.Size(256<<20), runtime)), 0o644)
	out := filepath.Join(filepath.Dir(job), "fio.json")
	before := r.B.counters(r.Ctx)
	if _, err := r.B.Run(r.Ctx, nil, "fio", "--output-format=json", "--output="+out, job); err != nil {
		// fio writes its errors to its output file, not to stderr.
		said, _ := os.ReadFile(out)
		if i := bytes.IndexByte(said, '{'); i > 0 {
			said = said[:i] // the messages before the JSON
		} else if len(said) > 4000 {
			said = said[len(said)-4000:]
		}
		r.Fatalf("fio: %v\n%s", err, said)
	}
	usage := r.B.counters(r.Ctx).since(before)
	raw, err := os.ReadFile(out)
	if err != nil {
		r.Fatalf("fio's output: %v", err)
	}
	var res struct {
		Jobs []struct {
			Name  string  `json:"jobname"`
			Read  fioSide `json:"read"`
			Write fioSide `json:"write"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		r.Fatalf("fio's output: %v", err)
	}
	for _, j := range res.Jobs {
		for _, side := range []struct {
			what string
			s    fioSide
		}{{"reads", j.Read}, {"writes", j.Write}} {
			if side.s.IOBytes == 0 {
				continue
			}
			pc := side.s.Clat.Percentile
			r.Record(Measure{What: fioLabels[j.Name] + " " + side.what, Bytes: side.s.IOBytes, Seconds: float64(side.s.Runtime) / 1000,
				MiBps: side.s.BW / (1 << 20), IOPS: side.s.IOPS, P50: pc["50.000000"] / 1e9, P95: pc["95.000000"] / 1e9, P99: pc["99.000000"] / 1e9})
		}
	}
	if len(r.Res.Measures) > 0 {
		r.Res.Measures[len(r.Res.Measures)-1].Usage = usage // the whole run's, on its last line
	}
}

type fioSide struct {
	IOBytes int64   `json:"io_bytes"`
	BW      float64 `json:"bw_bytes"`
	IOPS    float64 `json:"iops"`
	Runtime int64   `json:"runtime"` // ms
	Clat    struct {
		Percentile map[string]float64 `json:"percentile"`
	} `json:"clat_ns"`
}

// ManyClients runs clients at once, each moving its files several at a
// time: each one's speed alongside the others, and all of them together.
// Then every client reads its files back at once, cold.
func (r *Run) ManyClients(clients []Client, streams int) {
	r.T.Helper()
	files := 4 * streams
	size := r.B.Size(ManyFileSize)
	sets := make([]Set, len(clients))
	for i, c := range clients {
		sets[i] = r.makeSet(c.Slug(), Numbered(files, size))
	}
	together := func(what string, fn func(i int, c Client, s Set) (Ops, error)) {
		r.T.Helper()
		var mu sync.Mutex
		var wg sync.WaitGroup
		var errs []string
		var total int64
		before := r.B.counters(r.Ctx)
		start := time.Now()
		for i, c := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				began := time.Now()
				ops, err := fn(i, c, sets[i])
				m := Measure{What: what + ", " + c.Label(), Files: files, Bytes: sets[i].Bytes(), Seconds: time.Since(began).Seconds()}
				m.percentiles(ops)
				mu.Lock()
				defer mu.Unlock()
				r.Record(m)
				total += sets[i].Bytes()
				if err != nil {
					errs = append(errs, c.Label()+": "+err.Error())
				}
			}()
		}
		wg.Wait()
		all := Measure{What: what + ", all together", Files: files * len(clients), Bytes: total, Seconds: time.Since(start).Seconds()}
		all.Usage = r.B.counters(r.Ctx).since(before)
		r.Record(all)
		if len(errs) > 0 {
			r.Fatalf("%s: %s", what, strings.Join(errs, "\n"))
		}
	}
	remote := func(c Client) string { return r.remote(c.Slug()) }
	together("write", func(i int, c Client, s Set) (Ops, error) {
		return c.Put(r.Ctx, Job{Local: s.Dir, Remote: remote(c), Names: s.Names(), Streams: streams})
	})
	r.Settle("all in the clouds after")
	r.RestartCold()
	reads := make([]string, len(clients))
	together("read cold", func(i int, c Client, s Set) (Ops, error) {
		reads[i] = r.Dir("read-" + c.Slug())
		return c.Get(r.Ctx, Job{Local: reads[i], Remote: remote(c), Names: s.Names(), Streams: streams})
	})
	for i, s := range sets {
		if err := s.Verify(reads[i]); err != nil {
			r.Errorf("%s read back: %v", clients[i].Label(), err)
		}
	}
}

// itoa writes a count with thousands separated, as the report does.
func itoa(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
