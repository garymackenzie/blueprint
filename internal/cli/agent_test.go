package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// bodyHub answers one canned reply per path and records request bodies.
type bodyHub struct {
	mu     sync.Mutex
	routes map[string]string
	paths  []string
	bodies []string
}

func (h *bodyHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.paths = append(h.paths, r.Method+" "+r.URL.RequestURI())
	h.bodies = append(h.bodies, string(data))
	body, ok := h.routes[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"agent is not connected"}`))
		return
	}
	_, _ = w.Write([]byte(body))
}

func TestAgentTools(t *testing.T) {
	t.Parallel()
	hub := &bodyHub{routes: map[string]string{
		"/api/v1/agents/retail/lyon/edge/-/tools": `{"tools":[{"name":"get_logs","read_only":true,"description":"The last lines. More text."},{"name":"x","read_only":false}]}`,
	}}
	code, out, errOut, _ := runWith(t, hub, nil, "", "agent", "tools", "retail/lyon/edge")
	if code != 0 || !strings.Contains(out, "get_logs  read-only   The last lines.") || !strings.Contains(out, "read-write") {
		t.Fatalf("tools: %d %q %q", code, out, errOut)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "agent", "tools", "retail/lyon/edge", "-o", "json")
	if code != 0 || !strings.Contains(out, `"name": "get_logs"`) {
		t.Fatalf("json: %d %q", code, out)
	}
	if code, _, _, _ = runWith(t, hub, nil, "", "agent", "tools", "retail/paris/edge"); code != 1 {
		t.Fatalf("offline agent: exit %d", code)
	}
}

func TestAgentCall(t *testing.T) {
	t.Parallel()
	hub := &bodyHub{routes: map[string]string{
		"/api/v1/agents/retail/lyon/edge/-/tools/get_logs/call":           `{"is_error":false,"result":{"lines":["one","two \u001b]52;c;eA==\u0007 end"]},"text":"2 lines","untrusted":true}`,
		"/api/v1/agents/retail/lyon/-/pi-1/tools/get_node_inventory/call": `{"is_error":false,"result":{"items":[],"total":0},"untrusted":true}`,
		"/api/v1/agents/retail/lyon/edge/-/tools/get_events/call":         `{"is_error":true,"text":"invalid input: type must be Warning or Normal"}`,
	}}
	code, out, errOut, _ := runWith(t, hub, nil, "", "agent", "call", "retail/lyon/edge", "get_logs",
		"namespace=shop", "pod=web-1", "tailLines=50", "previous=true", "--timeout", "44.5s")
	if code != 0 || out != "one\ntwo \\x1b]52;c;eA==\\x07 end\n" {
		t.Fatalf("logs: %d %q %q", code, out, errOut)
	}
	var req struct {
		Arguments      map[string]any `json:"arguments"`
		TimeoutSeconds int            `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(hub.bodies[0]), &req); err != nil {
		t.Fatal(err)
	}
	if req.Arguments["pod"] != "web-1" || req.Arguments["tailLines"] != float64(50) || req.Arguments["previous"] != true || req.TimeoutSeconds != 45 {
		t.Fatalf("request = %+v", req)
	}

	code, out, _, _ = runWith(t, hub, nil, "", "agent", "call", "retail/lyon/-/pi-1", "get_node_inventory", `kind=Package`)
	if code != 0 || !strings.Contains(out, `"total": 0`) {
		t.Fatalf("inventory: %d %q", code, out)
	}
	code, _, errOut, _ = runWith(t, hub, nil, "", "agent", "call", "retail/lyon/edge", "get_events", "type=Fatal")
	if code != 1 || !strings.Contains(errOut, "type must be Warning or Normal") {
		t.Fatalf("tool error: %d %q", code, errOut)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "agent", "call", "retail/lyon/edge", "get_events", "-o", "json")
	if code != 0 || !strings.Contains(out, `"is_error": true`) {
		t.Fatalf("tool error as json: %d %q", code, out)
	}

	for _, args := range [][]string{
		{"agent", "call", "retail/lyon/edge"},                        // no tool
		{"agent", "call", "retail/lyon", "get_logs"},                 // bad agent
		{"agent", "call", "retail/lyon/-/-", "get_logs"},             // no cluster or node
		{"agent", "call", "-/lyon/edge", "get_logs"},                 // no fleet
		{"agent", "call", "retail/lyon/edge", "get_logs", "novalue"}, // not key=value
		{"agent", "call", "retail/lyon/edge", "get_logs", "--timeout", "10m"},
		{"agent", "call", "retail/lyon/edge", "get_logs", "-o", "yaml"},
		{"agent", "tools", "retail/lyon/edge", "-o", "yaml"},
	} {
		if code, _, _, _ := runWith(t, hub, nil, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestToolArg(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		key  string
		want any
	}{
		{"n=5", "n", int64(5)},
		{"b=true", "b", true},
		{"b=True", "b", "True"},
		{"s=web-1", "s", "web-1"},
		{"list=[1,2]", "list", []any{float64(1), float64(2)}},
		{"obj={bad", "obj", "{bad"},
		{"empty=", "empty", ""},
		{`name="123"`, "name", "123"},
		{"name='0042'", "name", "0042"},
	}
	for _, tc := range tests {
		k, v, err := toolArg(tc.in)
		if err != nil || k != tc.key {
			t.Fatalf("%q: %q %v", tc.in, k, err)
		}
		gotJSON, _ := json.Marshal(v)
		wantJSON, _ := json.Marshal(tc.want)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("%q = %s, want %s", tc.in, gotJSON, wantJSON)
		}
	}
	if _, _, err := toolArg("=x"); err == nil {
		t.Fatal("empty key accepted")
	}
}

func TestAuditToolCalls(t *testing.T) {
	t.Parallel()
	hub := &bodyHub{routes: map[string]string{
		"/api/v1/audit/tool-calls": `{"calls":[
			{"id":2,"at":"2026-12-01T10:00:00Z","fleet":"retail","site":"lyon","cluster":"edge","tool":"get_logs","arguments":{"pod":"web-1","namespace":"shop"},"caller":"ana","outcome":"ok","duration_ms":120},
			{"id":1,"at":"2026-12-01T09:00:00Z","fleet":"retail","site":"paris","node":"pi-1","tool":"get_node_inventory","arguments":{},"caller":"bo","outcome":"error","error":"` + strings.Repeat("x", 60) + `","duration_ms":3}
		],"next":""}`,
	}}
	code, out, errOut, _ := runWith(t, hub, nil, "", "audit", "tool-calls", "--fleet", "retail", "--site", "lyon", "--limit", "10")
	if code != 0 || !strings.Contains(out, "ana") || !strings.Contains(out, "retail/lyon/edge") || !strings.Contains(out, "namespace=shop pod=web-1") ||
		!strings.Contains(out, "retail/paris/pi-1") || !strings.Contains(out, "error: xxx") || !strings.Contains(out, "120ms") {
		t.Fatalf("audit: %d %q %q", code, out, errOut)
	}
	if !strings.Contains(hub.paths[0], "fleet=retail") || !strings.Contains(hub.paths[0], "site=lyon") || !strings.Contains(hub.paths[0], "limit=10") {
		t.Fatalf("query: %v", hub.paths)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "audit", "tool-calls", "-o", "json")
	if code != 0 || !strings.Contains(out, `"caller": "ana"`) {
		t.Fatalf("json: %d %q", code, out)
	}
	if code, _, _, _ = runWith(t, hub, nil, "", "audit", "tool-calls", "extra"); code != 2 {
		t.Fatalf("extra argument: exit %d", code)
	}
	if got := argSummary([]byte(`{"q":"` + strings.Repeat("é", 80) + `"}`)); len([]rune(got)) != 60 || !strings.HasSuffix(got, "...") {
		t.Fatalf("long summary = %q", got)
	}
	if argSummary([]byte(`not json`)) != "-" {
		t.Fatal("bad arguments summary")
	}
}

func TestTerminalSafe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"mixed", "a\tb\x1b[2Kc\u202ed\x7f", `a	b\x1b[2Kc\u202ed\x7f`},
		{"plain", "héllo wörld", "héllo wörld"},
		{"C1", "a\u0085b", `a\u0085b`},
		{"line separator", "a\u2028b", `a\u2028b`},
		{"paragraph separator", "a\u2029b", `a\u2029b`},
		{"ALM", "a\u061cb", `a\u061cb`},
		{"LRM", "a\u200eb", `a\u200eb`},
		{"RLM", "a\u200fb", `a\u200fb`},
		{"LRE", "a\u202ab", `a\u202ab`},
		{"RLE", "a\u202bb", `a\u202bb`},
		{"PDF", "a\u202cb", `a\u202cb`},
		{"LRO", "a\u202db", `a\u202db`},
		{"RLO", "a\u202eb", `a\u202eb`},
		{"LRI", "a\u2066b", `a\u2066b`},
		{"RLI", "a\u2067b", `a\u2067b`},
		{"FSI", "a\u2068b", `a\u2068b`},
		{"PDI", "a\u2069b", `a\u2069b`},
		{"near bidi left alone", "\u061b\u200d\u2029\u202f\u2065\u206a", "\u061b\u200d\\u2029\u202f\u2065\u206a"},
	} {
		if got := terminalSafe(tc.in); got != tc.want {
			t.Errorf("%s: terminalSafe(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	if got := clip("héllo wörld", 8); got != "héllo..." {
		t.Fatalf("clip = %q", got)
	}
}
