package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const driftListReply = `{"targets": [
  {"target": {"fleet": "retail", "site": "lyon", "cluster": "edge"}, "status": "ok", "digest": "cd",
   "layers": [{"layer": 2, "drifted": 2, "missing": 1}, {"layer": 6, "unknown": 3}, {"layer": 9, "drifted": 1}],
   "drifted": 3, "unknown": 3, "failedInvariants": 1, "stale": true, "changedAt": "2026-12-01T09:00:00Z"},
  {"target": {"fleet": "retail", "site": "nice\u001b[2J\tx", "cluster": ""}, "status": "desired-invalid", "digest": "ef",
   "layers": [], "drifted": 0, "unknown": 0, "failedInvariants": 0, "stale": false, "changedAt": "2026-12-01T09:00:00Z"}
], "next": "c2"}`

func TestDriftList(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{reply: driftListReply}
	code, out, errOut := runBP(t, hub, "drift", "list", "retail", "--layer", "os", "--state", "drifted",
		"--group", "asia", "--group", "eu", "--label", "region=eu", "--label", "type=hyper", "--stale", "--invalid", "--limit", "10")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	want := "/api/v1/drift/retail?group=asia&group=eu&label=region%3Deu&label=type%3Dhyper&layer=os&limit=10&stale=true&state=drifted&status=desired-invalid"
	if hub.path != want {
		t.Errorf("asked %s\nwant  %s", hub.path, want)
	}
	for _, s := range []string{
		"TARGET", "F/O/K/C/P/W", "lyon/edge", "-/3/-/-/-/?", "stale", "desired-invalid", "-/-/-/-/-/-",
		"more: use --all or narrow the filter",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\tx") {
		t.Errorf("control characters from a site name reached the terminal:\n%q", out)
	}

	code, out, _ = runBP(t, &fakeHub{reply: `{"targets": []}`}, "drift", "list", "retail", "-o", "json")
	var got []any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
		t.Errorf("json: %d %s", code, out)
	}
	if code, out, _ = runBP(t, &fakeHub{reply: `{"targets": []}`}, "drift", "list", "retail"); code != 0 || strings.Contains(out, "more:") {
		t.Errorf("last page: %d %s", code, out)
	}

	for _, args := range [][]string{
		{"drift", "list"},
		{"drift", "list", "retail/lyon"},
		{"drift", "list", "retail", "--layer", "network"},
		{"drift", "list", "retail", "--label", "region"},
		{"drift", "list", "retail", "--limit", "0"},
		{"drift", "list", "retail", "-o", "yaml"},
		{"drift", "nothing"},
	} {
		if code, _, _ = runBP(t, &fakeHub{reply: `{"targets": []}`}, args...); code == 0 {
			t.Errorf("%v passed", args)
		}
	}
	if code, _, _ = runBP(t, &fakeHub{code: 404, reply: `{"error":"not found"}`}, "drift", "list", "retail"); code == 0 {
		t.Error("a 404 passed")
	}
}

// pagedHub serves n targets a page at a time and counts the requests.
type pagedHub struct {
	mu       sync.Mutex
	n        int
	requests int
	limits   []string
}

func (p *pagedHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests++
	q := r.URL.Query()
	p.limits = append(p.limits, q.Get("limit"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	from, _ := strconv.Atoi(q.Get("after"))
	to := min(from+limit, p.n)
	var targets []string
	for i := from; i < to; i++ {
		targets = append(targets, fmt.Sprintf(`{"target":{"fleet":"retail","site":"s%d"},"status":"ok","layers":[]}`, i))
	}
	next := ""
	if to < p.n {
		next = strconv.Itoa(to)
	}
	_, _ = fmt.Fprintf(w, `{"targets":[%s],"next":%q}`, strings.Join(targets, ","), next)
}

func runPaged(t *testing.T, hub http.Handler, args ...string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	env := map[string]string{"BP_HUB_API_URL": srv.URL, "BP_API_TOKEN": "tok"}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] })
	return code, out.String() + errOut.String()
}

func TestDriftListAll(t *testing.T) {
	t.Parallel()
	hub := &pagedHub{n: 2500}
	code, out := runPaged(t, hub, "drift", "list", "retail", "--all", "-o", "json")
	var got []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || len(got) != 2500 || hub.requests != 3 || hub.limits[0] != "1000" {
		t.Fatalf("--all: code %d, %d targets in %d requests (limits %v)", code, len(got), hub.requests, hub.limits)
	}

	// The guard: --all stops at 20k targets and says so.
	big := &pagedHub{n: driftListMost + 500}
	code, out = runPaged(t, big, "drift", "list", "retail", "--all")
	if code != 0 || !strings.Contains(out, "stopped at 20000 targets") || big.requests != driftListMost/driftListPage {
		t.Errorf("guard: code %d, %d requests, tail %q", code, big.requests, out[max(0, len(out)-80):])
	}
}
