// Package soak analyses an agent footprint soak (#28, CLAUDE.md invariant 9):
// samples that scripts/soak-agent.sh takes of a running agent (resident
// memory, CPU, disk writes, log volume, cgroup limit events) are checked
// against the budget of 50 MiB RSS and 50 millicores at steady state, and the
// SD-card write budget of docs/footprint.md.
package soak

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const mib = 1 << 20

// columns is the CSV header the soak script writes. Counters (cpu, writes,
// log bytes, throttling, memory events) are cumulative since the start.
var columns = []string{"t_s", "pid", "rss_kib", "cpu_usec", "write_bytes_proc", "write_bytes_cgroup", "log_bytes", "throttled_usec", "mem_high", "mem_max"}

// Sample is one measurement of the agent.
type Sample struct {
	T          time.Duration // since the soak started
	PID        int
	RSS        uint64 // bytes
	CPU        time.Duration
	WriteProc  uint64 // /proc/<pid>/io write_bytes
	WriteCG    uint64 // cgroup io.stat wbytes
	Log        uint64 // bytes the agent logged
	Throttled  time.Duration
	MemHigh    uint64 // cgroup memory.events "high"
	MemMax     uint64 // cgroup memory.events "max" + "oom"
	cumulative [6]uint64
}

// ParseCSV reads the soak script's samples.
func ParseCSV(r io.Reader) ([]Sample, error) {
	rows, err := csv.NewReader(r).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("reading samples: %w", err)
	}
	if len(rows) == 0 || strings.Join(rows[0], ",") != strings.Join(columns, ",") {
		return nil, fmt.Errorf("samples: want the header %s", strings.Join(columns, ","))
	}
	if len(rows) < 2 {
		return nil, errors.New("samples: no rows")
	}
	out := make([]Sample, 0, len(rows)-1)
	for i, row := range rows[1:] {
		var v [10]uint64
		for j, cell := range row {
			if v[j], err = strconv.ParseUint(cell, 10, 64); err != nil {
				return nil, fmt.Errorf("samples row %d, %s: %w", i+1, columns[j], err)
			}
		}
		s := Sample{
			T: time.Duration(v[0]) * time.Second, PID: int(v[1]), RSS: v[2] * 1024, //nolint:gosec // PIDs fit an int
			CPU: usec(v[3]), WriteProc: v[4], WriteCG: v[5], Log: v[6],
			Throttled: usec(v[7]), MemHigh: v[8], MemMax: v[9],
			cumulative: [6]uint64{v[3], v[5], v[6], v[7], v[8], v[9]},
		}
		if len(out) > 0 {
			prev := out[len(out)-1]
			if s.T <= prev.T {
				return nil, fmt.Errorf("samples row %d: time goes backwards", i+1)
			}
			// /proc counters restart with the process; cgroup ones must not drop.
			for k, c := range s.cumulative {
				if s.PID == prev.PID && c < prev.cumulative[k] {
					return nil, fmt.Errorf("samples row %d: a cumulative counter went down", i+1)
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// usec converts a microsecond counter, saturating far beyond any real soak.
func usec(v uint64) time.Duration {
	return time.Duration(min(v, math.MaxInt64/1000)) * time.Microsecond
}

// Budget is what the agent must stay within.
type Budget struct {
	RSS      uint64        // bytes, at any sample after the warm-up
	CPUMilli float64       // average over any Window after the warm-up
	Window   time.Duration // CPU averaging window
	Warmup   time.Duration // ignored at the start
	// WritesPerHour bounds disk writes plus log bytes (docs/footprint.md).
	WritesPerHour uint64
	// LeakFraction: fail if the last quarter's peak RSS exceeds the first
	// quarter's by more than this fraction (and by at least 1 MiB).
	LeakFraction float64
	// PiFactor estimates Raspberry Pi CPU from a faster machine's (report
	// only, a warning); 0 when measuring on a Pi.
	PiFactor float64
}

// DefaultBudget is PLAN §3.9 and docs/footprint.md.
var DefaultBudget = Budget{
	RSS: 50 * mib, CPUMilli: 50, Window: 5 * time.Minute, Warmup: 10 * time.Minute,
	WritesPerHour: 10 * mib, LeakFraction: 0.10, PiFactor: 3,
}

// Duration is a time.Duration that reads well in JSON ("1h50m0s").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Result is the outcome of one soak.
type Result struct {
	Mode    string   `json:"mode"`
	Arch    string   `json:"arch"`
	Host    string   `json:"host"`
	Steady  Duration `json:"steady"` // measured after the warm-up
	Samples int      `json:"samples"`
	Budget  struct {
		RSSMiB           float64  `json:"rss_mib"`
		CPUMilli         float64  `json:"cpu_millicores"`
		Window           Duration `json:"cpu_window"`
		WritesPerHourMiB float64  `json:"writes_per_hour_mib"`
	} `json:"budget"`

	MaxRSSMiB          float64 `json:"max_rss_mib"`
	FirstQuarterRSSMiB float64 `json:"first_quarter_rss_mib"`
	LastQuarterRSSMiB  float64 `json:"last_quarter_rss_mib"`
	CPUMeanMilli       float64 `json:"cpu_mean_millicores"`
	CPUMaxWindowMilli  float64 `json:"cpu_max_window_millicores"`
	PiEquivalentMilli  float64 `json:"pi_equivalent_millicores,omitempty"`
	WritesPerHourMiB   float64 `json:"writes_per_hour_mib"` // disk writes + log bytes
	LogPerHourMiB      float64 `json:"log_per_hour_mib"`
	Restarts           int     `json:"restarts"`

	Failures []string `json:"failures"`
	Warnings []string `json:"warnings"`
}

// Passed reports whether the agent stayed within budget.
func (r *Result) Passed() bool { return len(r.Failures) == 0 }

func (r *Result) fail(format string, args ...any) {
	r.Failures = append(r.Failures, fmt.Sprintf(format, args...))
}

// Analyze checks samples against b.
func Analyze(samples []Sample, b Budget) Result {
	var r Result
	r.Budget.RSSMiB, r.Budget.CPUMilli, r.Budget.Window = float64(b.RSS)/mib, b.CPUMilli, Duration(b.Window)
	r.Budget.WritesPerHourMiB = float64(b.WritesPerHour) / mib
	var steady []Sample
	for i, s := range samples {
		if i > 0 && s.PID != samples[i-1].PID {
			r.Restarts++
		}
		if s.T >= b.Warmup {
			steady = append(steady, s)
		}
	}
	r.Samples = len(steady)
	if len(steady) < 2 || steady[len(steady)-1].T-steady[0].T < b.Window {
		r.fail("only %d samples of steady state after the %v warm-up: need at least one %v window", len(steady), b.Warmup, b.Window)
		return r
	}
	first, last := steady[0], steady[len(steady)-1]
	span := last.T - first.T
	r.Steady = Duration(span)
	if r.Restarts > 0 {
		r.fail("agent restarted %d times", r.Restarts)
	}

	r.memory(steady, b)
	r.cpu(steady, b)
	r.disk(first, last)
	r.limits(first, last)
	return r
}

// memory checks the peak RSS and whether it keeps growing (a leak).
func (r *Result) memory(steady []Sample, b Budget) {
	first, span := steady[0], steady[len(steady)-1].T-steady[0].T
	var maxRSS, q1, q4 uint64
	for _, s := range steady {
		maxRSS = max(maxRSS, s.RSS)
		switch at := s.T - first.T; {
		case at <= span/4:
			q1 = max(q1, s.RSS)
		case at >= span*3/4:
			q4 = max(q4, s.RSS)
		}
	}
	r.MaxRSSMiB, r.FirstQuarterRSSMiB, r.LastQuarterRSSMiB = float64(maxRSS)/mib, float64(q1)/mib, float64(q4)/mib
	if maxRSS > b.RSS {
		r.fail("RSS %.1f MiB over %.0f MiB", r.MaxRSSMiB, r.Budget.RSSMiB)
	}
	if q4 > q1+mib && float64(q4) > float64(q1)*(1+b.LeakFraction) {
		r.fail("RSS grew from %.1f MiB (first quarter) to %.1f MiB (last quarter): a leak?", r.FirstQuarterRSSMiB, r.LastQuarterRSSMiB)
	}
}

// cpu checks the busiest window; the mean is reported too.
func (r *Result) cpu(steady []Sample, b Budget) {
	first, last := steady[0], steady[len(steady)-1]
	span := last.T - first.T
	r.CPUMeanMilli = milli(last.CPU-first.CPU, span)
	if r.Restarts == 0 {
		j := 0
		for i := range steady {
			for j < len(steady) && steady[j].T-steady[i].T < b.Window {
				j++
			}
			if j == len(steady) {
				break
			}
			r.CPUMaxWindowMilli = max(r.CPUMaxWindowMilli, milli(steady[j].CPU-steady[i].CPU, steady[j].T-steady[i].T))
		}
	}
	if r.CPUMaxWindowMilli > b.CPUMilli {
		r.fail("CPU %.1f millicores over a %v window, budget %.0f", r.CPUMaxWindowMilli, b.Window, b.CPUMilli)
	}
	if b.PiFactor > 0 {
		r.PiEquivalentMilli = r.CPUMaxWindowMilli * b.PiFactor
		if r.PiEquivalentMilli > b.CPUMilli {
			r.Warnings = append(r.Warnings, fmt.Sprintf("Pi-equivalent CPU %.0f millicores (×%.1f, provisional until #107) over %.0f",
				r.PiEquivalentMilli, b.PiFactor, b.CPUMilli))
		}
	}
}

// disk checks what the agent writes itself (the larger of the two
// counters), plus what it logs (the journal or container runtime writes that).
func (r *Result) disk(first, last Sample) {
	hours := (last.T - first.T).Hours()
	written := max(last.WriteProc-first.WriteProc, last.WriteCG-first.WriteCG)
	if r.Restarts > 0 {
		written = last.WriteCG - first.WriteCG
	}
	logged := last.Log - first.Log
	r.WritesPerHourMiB = float64(written+logged) / mib / hours
	r.LogPerHourMiB = float64(logged) / mib / hours
	if r.WritesPerHourMiB > r.Budget.WritesPerHourMiB {
		r.fail("writes %.1f MiB/h over %.0f MiB/h (log %.1f MiB/h)", r.WritesPerHourMiB, r.Budget.WritesPerHourMiB, r.LogPerHourMiB)
	}
}

// limits: the systemd unit and pod limits sit above the budget; hitting
// them would hide a breach (throttling caps CPU, reclaim caps memory).
func (r *Result) limits(first, last Sample) {
	if d := last.Throttled - first.Throttled; d > 0 {
		r.fail("CPU throttled for %v by the cgroup limit", d)
	}
	if d := (last.MemHigh - first.MemHigh) + (last.MemMax - first.MemMax); d > 0 {
		r.fail("%d memory limit events (memory.events high/max)", d)
	}
}

func milli(cpu, wall time.Duration) float64 {
	return float64(cpu) / float64(wall) * 1000
}

func (r *Result) name() string { return "soak-" + r.Mode + "-" + r.Arch }

// WriteFiles writes soak-<mode>-<arch>.json and .md into dir.
func (r *Result) WriteFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("report dir: %w", err)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, r.name()+".json"), append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("writing report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, r.name()+".md"), []byte(r.Markdown()), 0o600); err != nil {
		return fmt.Errorf("writing report: %w", err)
	}
	return nil
}

// Markdown renders the result for a CI step summary.
func (r *Result) Markdown() string {
	b := &strings.Builder{}
	verdict := "passed"
	if !r.Passed() {
		verdict = "FAILED"
	}
	fmt.Fprintf(b, "### Soak: %s agent on %s (%s): %s\n\n", r.Mode, r.Arch, r.Host, verdict)
	fmt.Fprintf(b, "%v of steady state, %d samples.\n\n", time.Duration(r.Steady), r.Samples)
	b.WriteString("| Measure | Result | Budget |\n|---|---|---|\n")
	fmt.Fprintf(b, "| Max RSS | %.1f MiB (first quarter %.1f, last quarter %.1f) | ≤ %.0f MiB |\n",
		r.MaxRSSMiB, r.FirstQuarterRSSMiB, r.LastQuarterRSSMiB, r.Budget.RSSMiB)
	fmt.Fprintf(b, "| CPU, busiest %v | %.1f millicores (mean %.1f) | ≤ %.0f millicores |\n",
		time.Duration(r.Budget.Window), r.CPUMaxWindowMilli, r.CPUMeanMilli, r.Budget.CPUMilli)
	if r.PiEquivalentMilli > 0 {
		fmt.Fprintf(b, "| Pi-equivalent CPU (estimate) | %.0f millicores | warning only until #107 |\n", r.PiEquivalentMilli)
	}
	fmt.Fprintf(b, "| Disk writes + logs | %.3f MiB/h (logs %.3f MiB/h) | ≤ %.0f MiB/h |\n",
		r.WritesPerHourMiB, r.LogPerHourMiB, r.Budget.WritesPerHourMiB)
	fmt.Fprintf(b, "| Restarts | %d | 0 |\n", r.Restarts)
	for _, list := range []struct {
		title string
		items []string
	}{{"Failures", r.Failures}, {"Warnings", r.Warnings}} {
		if len(list.items) == 0 {
			continue
		}
		fmt.Fprintf(b, "\n**%s**\n\n", list.title)
		for _, f := range list.items {
			fmt.Fprintf(b, "- %s\n", f)
		}
	}
	return b.String()
}
