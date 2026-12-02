package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSamples(t *testing.T, rss int) string {
	t.Helper()
	b := &strings.Builder{}
	b.WriteString("t_s,pid,rss_kib,cpu_usec,write_bytes_proc,write_bytes_cgroup,log_bytes,throttled_usec,mem_high,mem_max\n")
	for i := range 41 { // 20 minutes every 30s
		fmt.Fprintf(b, "%d,7,%d,%d,0,0,0,0,0,0\n", i*30, rss, i*30*5000)
	}
	p := filepath.Join(t.TempDir(), "samples.csv")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRun(t *testing.T) {
	t.Parallel()
	out := t.TempDir()
	if got := run([]string{"-samples", writeSamples(t, 20*1024), "-mode", "node", "-arch", "amd64", "-out", out}); got != 0 {
		t.Fatalf("within budget: exit %d", got)
	}
	if _, err := os.Stat(filepath.Join(out, "soak-node-amd64.md")); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"-samples", writeSamples(t, 60*1024), "-mode", "node", "-arch", "amd64", "-out", out}); got != 1 {
		t.Fatalf("over budget: exit %d", got)
	}
	bad := filepath.Join(t.TempDir(), "bad.csv")
	if err := os.WriteFile(bad, []byte("nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"missing flags": {"-mode", "node"},
		"unknown flag":  {"-bogus"},
		"no file":       {"-samples", filepath.Join(out, "absent.csv"), "-mode", "node", "-arch", "x"},
		"bad samples":   {"-samples", bad, "-mode", "node", "-arch", "x"},
		"bad out dir":   {"-samples", writeSamples(t, 1024), "-mode", "node", "-arch", "x", "-out", filepath.Join(bad, "sub")},
	} {
		if got := run(args); got != 2 {
			t.Errorf("%s: exit %d, want 2", name, got)
		}
	}
}
