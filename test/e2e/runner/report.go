package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Result is one scenario's outcome and measurements.
type Result struct {
	Scenario string `json:"scenario"`
	Protocol string `json:"protocol"`
	Client   string `json:"client"`
	Passed   bool   `json:"passed"`
	Error    string `json:"error,omitempty"`
	Files    int    `json:"files,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
	// Write and Read are how long the client took, in seconds.
	Write float64 `json:"write_seconds,omitempty"`
	Read  float64 `json:"read_seconds,omitempty"`
	// Visible is how long after the client finished every file read whole
	// through the web app, in seconds: the files' checks included.
	Visible float64 `json:"visible_seconds,omitempty"`
}

// Results are a run's results, written to its report directory.
type Results struct {
	mu       sync.Mutex
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished"`
	Profile  string         `json:"profile"`
	Results  []Result       `json:"results"`
	Clouds   []CloudAccount `json:"clouds,omitempty"`
}

// Add records a result.
func (r *Results) Add(res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Results = append(r.Results, res)
}

// Failed reports whether any scenario failed.
func (r *Results) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.Results {
		if !x.Passed {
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

// Write writes results.json and summary.md into dir.
func (r *Results) Write(dir string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	var b strings.Builder
	passed := 0
	for _, x := range r.Results {
		if x.Passed {
			passed++
		}
	}
	fmt.Fprintf(&b, "# End-to-end run %s\n\n", filepath.Base(dir))
	fmt.Fprintf(&b, "%d of %d scenarios passed, in %s. Redundancy profile: %s.\n\n", passed, len(r.Results),
		r.Finished.Sub(r.Started).Round(time.Second), r.Profile)
	b.WriteString("| Scenario | Protocol | Client | Result | Data | Write | Read | Write MiB/s | Read MiB/s | In the web app after |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	results := append([]Result(nil), r.Results...)
	sort.SliceStable(results, func(i, j int) bool { return results[i].Scenario < results[j].Scenario })
	for _, x := range results {
		status := "passed"
		if !x.Passed {
			status = "**failed**"
		}
		data := "-"
		if x.Files > 0 {
			data = fmt.Sprintf("%d files, %.1f MiB", x.Files, float64(x.Bytes)/(1<<20))
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", x.Scenario, x.Protocol, x.Client, status, data,
			secs(x.Write), secs(x.Read), mbps(x.Bytes, x.Write), mbps(x.Bytes, x.Read), secs(x.Visible))
	}
	for _, x := range results {
		if x.Error != "" {
			fmt.Fprintf(&b, "\n**%s** failed:\n\n```\n%s\n```\n", x.Scenario, strings.TrimSpace(x.Error))
		}
	}
	if len(r.Clouds) > 0 {
		b.WriteString("\n## Cloud accounts\n\n| Account | Kind | Latency | Jitter | Requests |\n| --- | --- | --- | --- | --- |\n")
		for _, c := range r.Clouds {
			requests := fmt.Sprint(c.Requests)
			if c.Kind == "disk" {
				requests = "-" // a folder: TritonDrive reaches it without cloudsim
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", c.Name, c.Kind, orDash(c.Conditions.Latency), orDash(c.Conditions.Jitter), requests)
		}
	}
	return os.WriteFile(filepath.Join(dir, "summary.md"), []byte(b.String()), 0o644)
}

func secs(s float64) string {
	if s == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f s", s)
}

func orDash(s string) string {
	if s == "" || s == "0s" {
		return "-"
	}
	return s
}
