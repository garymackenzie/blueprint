package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestWriteIncludesAllMetrics(t *testing.T) {
	t.Parallel()
	c := New(Info{Mode: "node", Version: "v0.1.0", Fleet: "retail", Site: "store-0042", Node: "node-a"})
	c.rss = func() (uint64, bool) { return 12345678, true }
	c.cpu = func() (float64, bool) { return 1.5, true }

	var b strings.Builder
	if err := c.Write(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`bp_agent_info{mode="node",version="v0.1.0",go="` + runtime.Version() + `",fleet="retail",site="store-0042",cluster="",node="node-a"} 1`,
		"# TYPE bp_agent_uptime_seconds gauge",
		"# TYPE go_goroutines gauge",
		"# TYPE go_heap_objects_bytes gauge",
		"# TYPE go_memory_total_bytes gauge",
		"# TYPE go_gc_cycles_total counter",
		"process_resident_memory_bytes 1.2345678e+07",
		"process_cpu_seconds_total 1.5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestWriteOmitsUnavailableProcessMetrics(t *testing.T) {
	t.Parallel()
	c := New(Info{Mode: "cluster"})
	c.rss = func() (uint64, bool) { return 0, false }
	c.cpu = func() (float64, bool) { return 0, false }
	var b strings.Builder
	if err := c.Write(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "process_") {
		t.Fatalf("process metrics should be omitted when unavailable:\n%s", b.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("gone") }

func TestWriteReportsWriterError(t *testing.T) {
	t.Parallel()
	if err := New(Info{}).Write(failingWriter{}); err == nil {
		t.Fatal("expected write error")
	}
}

func TestServeHTTP(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	New(Info{Mode: "node"}).ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("got %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), "bp_agent_info") {
		t.Fatal("body missing metrics")
	}
}

func TestParseStatm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{in: "2000 512 100 10 0 300 0\n", want: 512 * 4096, ok: true},
		{in: "2000", ok: false},
		{in: "2000 x", ok: false},
	}
	for _, tt := range tests {
		got, ok := parseStatm(tt.in, 4096)
		if ok != tt.ok || got != tt.want {
			t.Errorf("parseStatm(%q) = %d,%v want %d,%v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestParseStat(t *testing.T) {
	t.Parallel()
	// comm with spaces and parentheses must not confuse the parser.
	good := "1234 (bp agent (x)) S 1 1234 1234 0 -1 4194560 100 0 0 0 250 50 0 0 20 0 8 0 100 0 0"
	got, ok := parseStat(good)
	if !ok || got != 3.0 {
		t.Fatalf("parseStat = %v,%v want 3,true", got, ok)
	}
	for _, bad := range []string{"no paren", "1 (x) S 1 2", "1 (x) S 1 2 3 4 5 6 7 8 9 a b"} {
		if _, ok := parseStat(bad); ok {
			t.Errorf("parseStat(%q) should fail", bad)
		}
	}
}

func TestReadProcOnLinux(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("procfs is Linux-only")
	}
	if rss, ok := readRSS(); !ok || rss == 0 {
		t.Fatalf("readRSS = %d,%v", rss, ok)
	}
	if _, ok := readCPU(); !ok {
		t.Fatal("readCPU failed")
	}
}
