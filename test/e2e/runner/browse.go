package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The browsing scenarios (PLAN.md, phase 3): listing folders, walking a
// tree and opening the first bytes of many files. And, for the files suite,
// a file written over one protocol read over the others.

// fixture makes a folder of files the browsing scenarios share: through
// an NFS mount, then a marker naming what it holds, under browse/made. A
// folder whose marker says it holds these files is there already; one
// half made is made again. Files' content follows from their names.
func (r *Run) fixture(folder string, files []File) {
	r.T.Helper()
	marker := path.Join("browse/made", strings.ReplaceAll(folder, "/", "_"))
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s %d %s\n", f.Name, f.Size, f.Sum)
	}
	want := fmt.Sprintf("%d files, %s\n", len(files), hex.EncodeToString(h.Sum(nil)))
	if got, err := r.B.Download(r.Ctx, path.Join(r.B.Creds.Folder, marker)); err == nil && string(got) == want {
		return
	}
	nfs := r.B.NFSKernel(r.T, "4.2")
	dir, unmount, err := nfs.Mount(r.Ctx)
	if err != nil {
		r.Fatalf("mounting to make %s: %v", folder, err)
	}
	defer unmount()
	root := filepath.Join(dir, filepath.FromSlash(folder))
	if err := os.RemoveAll(root); err != nil {
		r.Fatalf("clearing %s: %v", folder, err)
	}
	folders := map[string]bool{root: true}
	for _, f := range files {
		folders[filepath.Dir(filepath.Join(root, f.Name))] = true
	}
	for d := range folders {
		if err := os.MkdirAll(d, 0o755); err != nil {
			r.Fatalf("making %s: %v", folder, err)
		}
	}
	names := make([]string, len(files))
	byName := make(map[string]File, len(files))
	for i, f := range files {
		names[i], byName[f.Name] = f.Name, f
	}
	if _, err := each(names, 8, func(n string) error {
		_, err := writeFile(filepath.Join(root, filepath.FromSlash(n)), byName[n].Content())
		return err
	}); err != nil {
		r.Fatalf("making %s: %v", folder, err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "browse/made"), 0o755); err != nil {
		r.Fatalf("%v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(marker)), []byte(want), 0o644); err != nil {
		r.Fatalf("%v", err)
	}
}

// emptyFiles are count empty files named f-00001 and on, in folder.
func emptyFiles(prefix string, count int) []File {
	files := make([]File, count)
	for i := range files {
		files[i] = Fixed(path.Join(prefix, fmt.Sprintf("f-%05d", i+1)), 0)
	}
	return files
}

// Listings lists folders of 100, 1,000 and 10,000 empty files with a
// client, each from a fresh mount for a mounted client, and checks it
// lists every one.
func (r *Run) Listings(c Client) {
	r.T.Helper()
	for _, n := range []int{r.B.Count(100), r.B.Count(1000), r.B.Count(10000)} {
		folder := "browse/list-" + strconv.Itoa(n)
		r.fixture(folder, emptyFiles("", n))
		var names []string
		what := "list " + itoa(n) + " files"
		if c.Mount != nil {
			dir, unmount, err := c.Mount(r.Ctx)
			if err != nil {
				r.Fatalf("mounting: %v", err)
			}
			r.Measure(what, n, 0, func() (Ops, error) {
				names, err = listDir(filepath.Join(dir, filepath.FromSlash(folder)))
				return nil, err
			})
			if err := unmount(); err != nil {
				r.Fatalf("unmounting: %v", err)
			}
		} else {
			r.Measure(what, n, 0, func() (ops Ops, err error) {
				names, err = c.List(r.Ctx, folder)
				return nil, err
			})
		}
		if len(names) != n {
			r.Errorf("%s: listed %d", what, len(names))
		}
	}
}

// TreeWalk walks a tree of 100 folders of 1,000 empty files on a client's
// mount, as find, ls -lR and rsync --dry-run do, each from a fresh mount.
func (r *Run) TreeWalk(c Client) {
	r.T.Helper()
	per := r.B.Count(TreeFolderSize)
	var files []File
	for d := range TreeFolders {
		files = append(files, emptyFiles(fmt.Sprintf("d-%03d", d+1), per)...)
	}
	r.fixture("browse/tree", files)
	total := len(files)
	walk := func(what string, check func(out string) error, prog string, args func(tree string) []string) {
		r.T.Helper()
		dir, unmount, err := c.Mount(r.Ctx)
		if err != nil {
			r.Fatalf("mounting: %v", err)
		}
		var out string
		r.Measure(what, total, 0, func() (Ops, error) {
			out, err = r.B.Run(r.Ctx, nil, prog, args(filepath.Join(dir, "browse", "tree"))...)
			return nil, err
		})
		if err := unmount(); err != nil {
			r.Fatalf("unmounting: %v", err)
		}
		if err := check(out); err != nil {
			r.Errorf("%s: %v", what, err)
		}
	}
	lines := func(want int, match func(string) bool) func(string) error {
		return func(out string) error {
			n := 0
			for _, l := range strings.Split(out, "\n") {
				if match(l) {
					n++
				}
			}
			if n != want {
				return fmt.Errorf("saw %d files of %d", n, want)
			}
			return nil
		}
	}
	walk("find", lines(total, func(l string) bool { return strings.Contains(l, "/f-") }), "find",
		func(tree string) []string { return []string{tree, "-type", "f"} })
	walk("ls -lR", lines(total, func(l string) bool { return strings.HasPrefix(l, "-") }), "ls",
		func(tree string) []string { return []string{"-lR", tree} })
	empty := r.Dir("rsync-to")
	walk("rsync --dry-run", func(out string) error {
		for _, l := range strings.Split(out, "\n") {
			// Number of files: 100,101 (reg: 100,000, dir: 101)
			if strings.HasPrefix(l, "Number of files:") {
				if strings.Contains(l, "reg: "+itoa(total)+",") || strings.Contains(l, "reg: "+itoa(total)+")") {
					return nil
				}
				return fmt.Errorf("%s, of %s files", strings.TrimSpace(l), itoa(total))
			}
		}
		return fmt.Errorf("no count in rsync's stats")
	}, "rsync", func(tree string) []string { return []string{"-a", "--dry-run", "--stats", tree + "/", empty + "/"} })
}

// Thumbnails reads the first 64 KiB of 300 photos of 3 MiB, as a
// thumbnail view does, cold -- TritonDrive restarted with an empty cache
// -- then again and a third time, checking the bytes. A first read fetches
// only the frames it needs and keeps nothing; the same block read from the
// start again is fetched whole and kept (ADR-0034), so the third is local.
func (r *Run) Thumbnails(c Client) {
	r.T.Helper()
	files := make([]File, r.B.Count(ThumbFiles))
	names := make([]string, len(files))
	for i := range files {
		files[i] = Fixed(fmt.Sprintf("t-%05d.bin", i+1), ThumbFileSize)
		names[i] = files[i].Name
	}
	r.fixture("browse/thumbs", files)
	r.RestartCold()
	for _, what := range []string{"first 64 KiB, cold", "first 64 KiB, again", "first 64 KiB, a third time"} {
		out := r.Dir("heads")
		r.Measure(what, len(files), int64(len(files))*ThumbHead, func() (Ops, error) {
			return c.Head(r.Ctx, Job{Local: out, Remote: "browse/thumbs", Names: names}, ThumbHead)
		})
		if err := VerifyHeads(files, out, ThumbHead); err != nil {
			r.Fatalf("%s: %v", what, err)
		}
	}
}

// Across writes a file with one client and measures how long each reader
// takes to read it whole, then the same when the file is written again
// with new content. Readers that mount keep the folder mounted and listed
// before the file comes, as a person's open folder window does; the others
// ask again every 50 ms.
func (r *Run) Across(writer Client, readers []Client) {
	r.T.Helper()
	folder := "browse/across/" + writer.Slug()
	if err := r.B.API(r.Ctx, "POST", "/api/files/"+r.B.Creds.Volume+"/mkdir", map[string]string{"path": path.Join(r.B.Creds.Folder, folder)}, nil); err != nil {
		r.Fatalf("making %s: %v", folder, err)
	}
	mounts := make([]string, len(readers))
	for i, c := range readers {
		if c.Mount == nil {
			continue
		}
		dir, unmount, err := c.Mount(r.Ctx)
		if err != nil {
			r.Fatalf("mounting %s: %v", c.Label(), err)
		}
		defer unmount()
		mounts[i] = dir
		if _, err := listDir(filepath.Join(dir, filepath.FromSlash(folder))); err != nil {
			r.Fatalf("listing with %s: %v", c.Label(), err)
		}
	}
	for _, version := range []string{"new file", "changed file"} {
		set := r.makeSet(strings.ReplaceAll(version, " ", "-"), map[string]int64{"seen.bin": 1 << 20})
		r.Measure(version+", written", 1, set.Bytes(), func() (Ops, error) {
			return writer.Put(r.Ctx, Job{Local: set.Dir, Remote: folder, Names: set.Names()})
		})
		written := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var measures []Measure
		var errs []string
		for i, c := range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := r.seen(c, mounts[i], folder, set.Files[0], written.Add(2*time.Minute))
				mu.Lock()
				defer mu.Unlock()
				measures = append(measures, Measure{What: version + ", read whole over " + c.Label(), Seconds: time.Since(written).Seconds()})
				if err != nil {
					errs = append(errs, c.Label()+": "+err.Error())
				}
			}()
		}
		wg.Wait()
		sort.Slice(measures, func(i, j int) bool { return measures[i].What < measures[j].What })
		for _, m := range measures {
			r.Record(m)
		}
		if len(errs) > 0 {
			r.Errorf("%s: %s", version, strings.Join(errs, "\n"))
		}
	}
}

// seen waits until a reader reads the file whole, as written.
func (r *Run) seen(c Client, mount, folder string, f File, deadline time.Time) error {
	local := r.Dir("seen-" + c.Slug())
	var last error
	for {
		var data []byte
		var err error
		if mount != "" {
			data, err = os.ReadFile(filepath.Join(mount, filepath.FromSlash(folder), f.Name))
		} else {
			ctx, cancel := context.WithDeadline(r.Ctx, deadline)
			_, err = c.Get(ctx, Job{Local: local, Remote: folder, Names: []string{f.Name}})
			cancel()
			if err == nil {
				data, err = os.ReadFile(filepath.Join(local, f.Name))
			}
		}
		if err == nil {
			if err = f.Check(data); err == nil {
				return nil
			}
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("not read whole after 2 minutes: %v", last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
