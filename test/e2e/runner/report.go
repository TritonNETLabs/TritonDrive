package runner

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Result is one scenario's outcome and measurements.
type Result struct {
	Scenario string `json:"scenario"`
	// Group is the scenario's kind: smoke, large file, small files, ...
	Group    string `json:"group"`
	Protocol string `json:"protocol"`
	Client   string `json:"client"`
	// Profile is the clouds' conditions, when the scenario set them.
	Profile string `json:"profile,omitempty"`
	Passed  bool   `json:"passed"`
	// Skipped says why the scenario did not run, when it did not: it then
	// neither passed nor failed.
	Skipped string `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
	// The smoke scenarios' figures.
	Files int   `json:"files,omitempty"`
	Bytes int64 `json:"bytes,omitempty"`
	// Write and Read are how long the client took, in seconds.
	Write float64 `json:"write_seconds,omitempty"`
	Read  float64 `json:"read_seconds,omitempty"`
	// Visible is how long after the client finished every file read whole
	// through the web app, in seconds: the files' checks included.
	Visible float64 `json:"visible_seconds,omitempty"`
	// Measures are the speed scenarios' figures.
	Measures []Measure `json:"measures,omitempty"`
}

// Machine is what the bench ran on: Docker's virtual machine, as the
// client container sees it.
type Machine struct {
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory_bytes"`
	Kernel string `json:"kernel"`
}

func machine() Machine {
	m := Machine{CPUs: runtime.NumCPU()}
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		m.Kernel = strings.TrimSpace(string(raw))
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
				kb, _ := strconv.ParseInt(f[1], 10, 64)
				m.Memory = kb << 10
			}
		}
	}
	return m
}

// Results are a run's results, written to its report directory.
type Results struct {
	mu  sync.Mutex
	dir string // written to after each scenario, if set
	// skips are the reasons given to Skip, by scenario, until the
	// scenario's result is added.
	skips    map[string]string
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Profile  string    `json:"profile"`
	Commit   string    `json:"commit,omitempty"`
	// NFSDelegations is "off" for a run without NFSv4 read delegations
	// (E2E_NFS_DELEGATIONS), to compare with one with them.
	NFSDelegations string         `json:"nfs_delegations,omitempty"`
	Scale          float64        `json:"scale"`
	Machine        Machine        `json:"machine"`
	Results        []Result       `json:"results"`
	Clouds         []CloudAccount `json:"clouds,omitempty"`
}

// Add records a result.
// The report is written again after each scenario, so a run stopped
// part way keeps what it measured.
func (r *Results) Add(res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Results = append(r.Results, res)
	if r.dir != "" {
		if err := r.write(r.dir); err != nil {
			fmt.Fprintln(os.Stderr, "e2e: writing the report:", err)
		}
	}
}

// Skip notes why a scenario is about to be skipped. A scenario skipped
// before its result was started is in the report too.
func (r *Results) Skip(scenario, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.skips == nil {
		r.skips = map[string]string{}
	}
	r.skips[scenario] = why
}

// Finish adds a scenario's result as it ends: passed, failed, or skipped
// and why.
func (r *Results) Finish(t testing.TB, res Result) {
	res.Passed = !t.Failed() && !t.Skipped()
	r.mu.Lock()
	why, noted := r.skips[res.Scenario]
	delete(r.skips, res.Scenario)
	r.mu.Unlock()
	if t.Skipped() && !t.Failed() {
		if !noted {
			why = "no reason given"
		}
		res.Skipped = why
	}
	r.Add(res)
}

// Failed reports whether any scenario failed.
func (r *Results) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.Results {
		if !x.Passed && x.Skipped == "" {
			return true
		}
	}
	return false
}

func mbps(bytes int64, seconds float64) string {
	if bytes == 0 || seconds <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", float64(bytes)/seconds/(1<<20))
}

// groups is the order the report shows the groups in; any other group
// comes after them.
var groups = []string{"smoke", "large file", "small files", "cloud profiles", "fio", "reread", "folder listings",
	"tree walk", "thumbnails", "across protocols", "many clients", "pool", "losses", "recovery"}

// Write writes results.json, summary.md and baseline.json into dir.
func (r *Results) Write(dir string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Scenarios skipped before they started a result.
	for _, name := range slices.Sorted(maps.Keys(r.skips)) {
		r.Results = append(r.Results, Result{Scenario: name, Skipped: r.skips[name]})
	}
	r.skips = nil
	return r.write(dir)
}

func (r *Results) write(dir string) error {
	r.Finished = time.Now().UTC()
	// The clouds' keys stay out of the report.
	for i := range r.Clouds {
		r.Clouds[i].SecretKey = ""
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), raw, 0o644); err != nil {
		return err
	}
	if err := r.writeBaseline(dir); err != nil {
		return err
	}
	var b strings.Builder
	passed, skipped := 0, 0
	for _, x := range r.Results {
		switch {
		case x.Passed:
			passed++
		case x.Skipped != "":
			skipped++
		}
	}
	fmt.Fprintf(&b, "# End-to-end run %s\n\n", filepath.Base(dir))
	fmt.Fprintf(&b, "%d of %d scenarios passed, in %s. Redundancy profile: %s.", passed, len(r.Results),
		r.Finished.Sub(r.Started).Round(time.Second), r.Profile)
	if skipped > 0 {
		fmt.Fprintf(&b, " **%d skipped.**", skipped)
	}
	if r.Scale != 1 {
		fmt.Fprintf(&b, " Scale %g.", r.Scale)
	}
	if r.Commit != "" {
		fmt.Fprintf(&b, " Commit %s.", r.Commit)
	}
	if r.NFSDelegations == "off" {
		b.WriteString(" NFSv4 read delegations off.")
	}
	fmt.Fprintf(&b, " Docker had %d CPUs and %.0f GiB.\n", r.Machine.CPUs, float64(r.Machine.Memory)/(1<<30))
	results := append([]Result(nil), r.Results...)
	sort.SliceStable(results, func(i, j int) bool { return results[i].Scenario < results[j].Scenario })
	byGroup := map[string][]Result{}
	for _, x := range results {
		byGroup[x.Group] = append(byGroup[x.Group], x)
	}
	if smoke := byGroup["smoke"]; len(smoke) > 0 {
		b.WriteString("\n| Scenario | Protocol | Client | Result | Data | Write | Read | Write MiB/s | Read MiB/s | In the web app after |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, x := range smoke {
			data := "-"
			if x.Files > 0 {
				data = fmt.Sprintf("%d files, %.1f MiB", x.Files, float64(x.Bytes)/(1<<20))
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", x.Scenario, x.Protocol, x.Client, status(x), data,
				secs(x.Write), secs(x.Read), mbps(x.Bytes, x.Write), mbps(x.Bytes, x.Read), secs(x.Visible))
		}
	}
	order := slices.Clone(groups)
	for _, x := range results {
		if !slices.Contains(order, x.Group) {
			order = append(order, x.Group)
		}
	}
	for _, g := range order {
		if g == "smoke" || len(byGroup[g]) == 0 {
			continue
		}
		title := "Other"
		if g != "" {
			title = strings.ToUpper(g[:1]) + g[1:]
		}
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		b.WriteString("| Scenario | Client | Result | Measure | Data | Time | MiB/s | Files/s | p50 | p95 | p99 | Cloud requests | Deletes | Up | Down |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, x := range byGroup[g] {
			client := strings.TrimSpace(x.Protocol + " " + x.Client)
			if x.Profile != "" {
				client += " (" + x.Profile + ")"
			}
			if len(x.Measures) == 0 {
				fmt.Fprintf(&b, "| %s | %s | %s | - | | | | | | | | | | | |\n", x.Scenario, client, status(x))
			}
			for i, m := range x.Measures {
				name, cl, st := x.Scenario, client, status(x)
				if i > 0 {
					name, cl, st = "", "", ""
				}
				fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", name, cl, st, m.What, data(m),
					secs(m.Seconds), rate(m), filesPerSec(m), ms(m.P50), ms(m.P95), ms(m.P99), usage(m.Usage))
			}
		}
	}
	for _, x := range results {
		if x.Skipped != "" {
			fmt.Fprintf(&b, "\n**%s** was skipped: %s\n", x.Scenario, strings.TrimSpace(x.Skipped))
		}
	}
	for _, x := range results {
		if x.Error != "" {
			fmt.Fprintf(&b, "\n**%s** failed:\n\n```\n%s\n```\n", x.Scenario, strings.TrimSpace(x.Error))
		}
	}
	if len(r.Clouds) > 0 {
		b.WriteString("\n## Cloud accounts\n\n| Account | Kind | Conditions | Requests | Deletes | Up | Down | Stored | Objects | Faults |\n" +
			"| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, c := range r.Clouds {
			requests, deletes := fmt.Sprint(c.Counters.Requests-c.Counters.Deletes), fmt.Sprint(c.Counters.Deletes)
			up, down := mib(c.Counters.BytesIn), mib(c.Counters.BytesOut)
			if c.Kind == "disk" {
				requests, deletes, up, down = "-", "-", "-", "-" // a folder: TritonDrive reaches it without cloudsim
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %d | %s |\n", c.Name, c.Kind, conditions(c.Conditions),
				requests, deletes, up, down, mib(c.Stored), c.Objects, faults(c.Counters.Faults))
		}
	}
	return os.WriteFile(filepath.Join(dir, "summary.md"), []byte(b.String()), 0o644)
}

// Baseline is a run's figures, by scenario and measure, to compare later
// runs with: baselines/<suite>.json is one, committed.
type Baseline struct {
	Commit         string             `json:"commit,omitempty"`
	NFSDelegations string             `json:"nfs_delegations,omitempty"`
	Taken          time.Time          `json:"taken"`
	Scale          float64            `json:"scale"`
	Machine        Machine            `json:"machine"`
	Figures        map[string]Figures `json:"figures"`
}

// Figures are one measure's: seconds, and the speeds and per-operation
// times that follow.
type Figures struct {
	Seconds     float64 `json:"seconds"`
	MiBps       float64 `json:"mib_per_second,omitempty"`
	FilesPerSec float64 `json:"files_per_second,omitempty"`
	IOPS        float64 `json:"iops,omitempty"`
	P50         float64 `json:"p50,omitempty"`
	P95         float64 `json:"p95,omitempty"`
	P99         float64 `json:"p99,omitempty"`
}

func (r *Results) writeBaseline(dir string) error {
	bl := Baseline{Commit: r.Commit, NFSDelegations: r.NFSDelegations, Taken: r.Finished, Scale: r.Scale, Machine: r.Machine, Figures: map[string]Figures{}}
	for _, x := range r.Results {
		if !x.Passed {
			continue
		}
		for _, m := range x.Measures {
			f := Figures{Seconds: round(m.Seconds), IOPS: round(m.IOPS), P50: round(m.P50), P95: round(m.P95), P99: round(m.P99)}
			if m.MiBps > 0 {
				f.MiBps = round(m.MiBps)
			} else if m.Bytes > 0 && m.Seconds > 0 {
				f.MiBps = round(float64(m.Bytes) / m.Seconds / (1 << 20))
			}
			if m.Files > 1 && m.Seconds > 0 {
				f.FilesPerSec = round(float64(m.Files) / m.Seconds)
			}
			bl.Figures[x.Scenario+"/"+m.What] = f
		}
	}
	if len(bl.Figures) == 0 {
		return nil
	}
	raw, err := json.MarshalIndent(bl, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "baseline.json"), raw, 0o644)
}

// round keeps four significant figures.
func round(f float64) float64 {
	if f == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 4, 64), 64)
	return v
}

func status(x Result) string {
	if x.Passed {
		return "passed"
	}
	if x.Skipped != "" {
		return "skipped"
	}
	return "**failed**"
}

func data(m Measure) string {
	switch {
	case m.Files > 1:
		return fmt.Sprintf("%d files, %s", m.Files, size(m.Bytes))
	case m.Bytes > 0:
		return size(m.Bytes)
	}
	return ""
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
}

func rate(m Measure) string {
	if m.MiBps > 0 {
		return fmt.Sprintf("%.1f", m.MiBps)
	}
	if m.Bytes == 0 {
		return ""
	}
	return mbps(m.Bytes, m.Seconds)
}

func filesPerSec(m Measure) string {
	if m.IOPS > 0 {
		return fmt.Sprintf("%.0f IOPS", m.IOPS)
	}
	if m.Files <= 1 || m.Seconds <= 0 {
		return ""
	}
	return fmt.Sprintf("%.0f", float64(m.Files)/m.Seconds)
}

func ms(s float64) string {
	if s == 0 {
		return ""
	}
	if s < 0.01 {
		return fmt.Sprintf("%.2f ms", s*1000)
	}
	return fmt.Sprintf("%.0f ms", s*1000)
}

func usage(u *Usage) string {
	if u == nil {
		return " | | | "
	}
	return fmt.Sprintf("%d | %d | %s | %s", u.Requests, u.Deletes, size(u.BytesUp), size(u.BytesDown))
}

func secs(s float64) string {
	if s == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f s", s)
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// conditions lists the ones set, as cloudsim reports them.
func conditions(c map[string]any) string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var p []string
	for _, k := range keys {
		p = append(p, fmt.Sprintf("%s %v", k, c[k]))
	}
	if len(p) == 0 {
		return "-"
	}
	return strings.Join(p, ", ")
}

func faults(f map[string]int64) string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var p []string
	for _, k := range keys {
		p = append(p, fmt.Sprintf("%s %d", k, f[k]))
	}
	if len(p) == 0 {
		return "-"
	}
	return strings.Join(p, ", ")
}
