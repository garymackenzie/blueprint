package soak

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const header = "t_s,pid,rss_kib,cpu_usec,write_bytes_proc,write_bytes_cgroup,log_bytes,throttled_usec,mem_high,mem_max\n"

// series writes a CSV of n samples every 30s with f giving each row's values.
func series(n int, f func(i int, t int) string) string {
	b := &strings.Builder{}
	b.WriteString(header)
	for i := range n {
		fmt.Fprintf(b, "%d,%s\n", i*30, f(i, i*30))
	}
	return b.String()
}

// healthy: 20 MiB, 5 millicores, a few KiB written, a line of log an hour.
func healthy(i, t int) string {
	return fmt.Sprintf("100,%d,%d,%d,%d,%d,0,0,0", 20*1024, t*5000, 4096*i/60, 4096*i/60, 100*i/120)
}

func analyze(t *testing.T, csv string) Result {
	t.Helper()
	samples, err := ParseCSV(strings.NewReader(csv))
	if err != nil {
		t.Fatal(err)
	}
	b := DefaultBudget
	b.Warmup, b.Window = 10*time.Minute, 5*time.Minute
	return Analyze(samples, b)
}

func TestAnalyzeHealthy(t *testing.T) {
	t.Parallel()
	r := analyze(t, series(2*60*2+1, healthy)) // 2 hours
	if !r.Passed() {
		t.Fatalf("failures: %q", r.Failures)
	}
	if r.MaxRSSMiB != 20 || r.CPUMaxWindowMilli < 4.9 || r.CPUMaxWindowMilli > 5.1 {
		t.Fatalf("rss %v MiB, cpu %v m", r.MaxRSSMiB, r.CPUMaxWindowMilli)
	}
	if r.Steady != Duration(110*time.Minute) {
		t.Fatalf("steady %v", r.Steady)
	}
	if r.WritesPerHourMiB > 0.01 || r.PiEquivalentMilli < 14.9 {
		t.Fatalf("writes %v MiB/h, pi-equivalent %v", r.WritesPerHourMiB, r.PiEquivalentMilli)
	}
}

func TestAnalyzeBreaches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		row  func(i, t int) string
		want string
	}{
		{"rss over budget", func(i, t int) string {
			rss := 20 * 1024
			if i == 100 {
				rss = 51 * 1024
			}
			return fmt.Sprintf("100,%d,%d,0,0,0,0,0,0", rss, t*5000)
		}, "RSS 51.0 MiB over 50 MiB"},
		{"cpu burst over a window", func(_, t int) string {
			cpu := t * 5000
			if t > 3000 {
				cpu += (t - 3000) * 60000 // +60m from 50 minutes on
			}
			return fmt.Sprintf("100,%d,%d,0,0,0,0,0,0", 20*1024, cpu)
		}, "CPU 65.0 millicores over a 5m0s window"},
		{"disk writes", func(i, t int) string {
			return fmt.Sprintf("100,%d,%d,0,%d,0,0,0,0", 20*1024, t*5000, i*200*1024) // 23 MiB/h
		}, "writes 23.4 MiB/h over 10 MiB/h"},
		{"logs count as writes", func(i, t int) string {
			return fmt.Sprintf("100,%d,%d,0,0,%d,0,0,0", 20*1024, t*5000, i*100*1024)
		}, "writes 11.7 MiB/h over 10 MiB/h"},
		{"leak", func(i, t int) string {
			return fmt.Sprintf("100,%d,%d,0,0,0,0,0,0", 20*1024+i*16, t*5000)
		}, "RSS grew from"},
		{"restart", func(i, t int) string {
			pid := 100
			if i > 50 {
				pid = 101
			}
			return fmt.Sprintf("%d,%d,%d,0,0,0,0,0,0", pid, 20*1024, t*5000)
		}, "agent restarted 1 times"},
		{"throttled", func(i, t int) string {
			return fmt.Sprintf("100,%d,%d,0,0,0,%d,0,0", 20*1024, t*5000, i)
		}, "CPU throttled"},
		{"memory pressure", func(i, t int) string {
			return fmt.Sprintf("100,%d,%d,0,0,0,0,%d,0", 20*1024, t*5000, i/100)
		}, "memory limit events"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := analyze(t, series(2*60*2+1, tt.row))
			if r.Passed() || !strings.Contains(strings.Join(r.Failures, "\n"), tt.want) {
				t.Fatalf("failures %q, want one containing %q", r.Failures, tt.want)
			}
		})
	}
}

func TestAnalyzeTooShortAndPiWarning(t *testing.T) {
	t.Parallel()
	r := analyze(t, series(25, healthy)) // 12 minutes: 2 minutes of steady state
	if r.Passed() || !strings.Contains(r.Failures[0], "steady state") {
		t.Fatalf("too short: %q", r.Failures)
	}
	r = analyze(t, series(2*60*2+1, func(_, t int) string { return fmt.Sprintf("100,%d,%d,0,0,0,0,0,0", 20*1024, t*20000) }))
	if !r.Passed() || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "Pi-equivalent") {
		t.Fatalf("20m on a fast runner: failures %q, warnings %q", r.Failures, r.Warnings)
	}
}

func TestParseCSVErrors(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"empty":       "",
		"bad header":  "a,b\n1,2\n",
		"bad number":  header + "0,1,x,0,0,0,0,0,0,0\n",
		"short row":   header + "0,1,2\n",
		"no rows":     header,
		"time order":  header + "30,1,1,0,0,0,0,0,0,0\n0,1,1,0,0,0,0,0,0,0\n",
		"counter dip": header + "0,1,1,9,0,0,0,0,0,0\n30,1,1,5,0,0,0,0,0,0\n",
	} {
		if _, err := ParseCSV(strings.NewReader(in)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestReportFiles(t *testing.T) {
	t.Parallel()
	r := analyze(t, series(2*60*2+1, healthy))
	r.Mode, r.Arch, r.Host = "node", "arm64", "runner"
	dir := t.TempDir()
	if err := r.WriteFiles(filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "out", "soak-node-arm64.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"node agent on arm64 (runner): passed", "20.0 MiB", "≤ 50 MiB", "Pi-equivalent"} {
		if !strings.Contains(string(md), w) {
			t.Errorf("markdown lacks %q:\n%s", w, md)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "out", "soak-node-arm64.json")); err != nil {
		t.Fatal(err)
	}
	r.Failures = []string{"boom"}
	if md := r.Markdown(); !strings.Contains(md, "FAILED") || !strings.Contains(md, "- boom") {
		t.Fatalf("failed report:\n%s", md)
	}
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteFiles(filepath.Join(blocker, "sub")); err == nil {
		t.Fatal("writing under a file succeeded")
	}
}
