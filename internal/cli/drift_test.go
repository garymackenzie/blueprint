package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

const driftReply = `{
  "status": "ok", "digest": "cd", "computedAt": "2026-12-01T10:00:00Z", "changedAt": "2026-12-01T09:00:00Z",
  "report": {
    "target": {"fleet": "retail", "site": "lyon", "cluster": "edge"}, "engine": 1, "revision": 7, "render": "ab",
    "agents": [], "stale": true,
    "layers": [{"layer": 2, "inSync": 9, "drifted": 1, "missing": 0, "unexpected": 0, "unknown": 1, "unchecked": 0, "invariantsFailed": 1}],
    "entries": [
      {"layer": 2, "state": "drifted", "resource": {"agent": "retail/lyon/edge/n1", "kind": "Sysctl", "name": "vm"},
       "path": "value", "expected": "1", "actual": "60\u001b[31m", "setBy": {"scope": "Global", "file": "global.yaml", "line": 3}},
      {"layer": 2, "state": "unknown", "resource": {"agent": "retail/lyon/edge/n1"}, "reason": "not-reported\tx", "setBy": {"scope": "Site lyon"}}
    ],
    "truncated": 4,
    "invariants": [
      {"rule": "no-privileged-pods", "layer": 6, "severity": "critical", "status": "fail", "reason": "1 privileged pod", "checked": 3},
      {"rule": "os-supported", "layer": 2, "severity": "high", "status": "pass", "checked": 1}
    ]
  }
}`

func TestDriftShow(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{reply: driftReply}
	code, out, errOut := runBP(t, hub, "drift", "show", "retail/lyon/edge", "--layer", "os", "--state", "drifted")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if hub.path != "/api/v1/drift/retail/sites/lyon?cluster=edge&layer=os&state=drifted" {
		t.Errorf("asked %s", hub.path)
	}
	for _, want := range []string{
		"retail/lyon/edge  revision 7", "stale:", "INVARIANTS FAILED", "os     9 ",
		"drifted", "Sysctl/vm", `"60\u001b[31m"`, "Global global.yaml:3",
		"not-reported x", "... and 4 more entries", "no-privileged-pods", "critical",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "os-supported") {
		t.Errorf("raw escape or a passing invariant in output:\n%s", out)
	}

	code, out, _ = runBP(t, hub, "drift", "show", "retail/lyon", "-o", "json")
	var got map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got["digest"] != "cd" {
		t.Errorf("json: %d %s", code, out)
	}
	if hub.path != "/api/v1/drift/retail/sites/lyon" {
		t.Errorf("asked %s", hub.path)
	}

	invalid := &fakeHub{reply: `{"status":"desired-invalid","report":{"revision":8,"layers":[],"entries":[],"invariants":[]}}`}
	if code, out, _ = runBP(t, invalid, "drift", "show", "retail/lyon"); code != 0 || !strings.Contains(out, "doesn't render") {
		t.Errorf("invalid: %d %s", code, out)
	}
	if code, _, _ = runBP(t, &fakeHub{reply: `{}`}, "drift", "show", "retail/lyon"); code == 0 {
		t.Error("an empty answer passed")
	}
	if code, _, _ = runBP(t, &fakeHub{code: 404, reply: `{"error":"no drift report"}`}, "drift", "show", "retail/lyon"); code == 0 {
		t.Error("a 404 passed")
	}
}

func TestDriftHistory(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{reply: `{"target":{"fleet":"retail","site":"lyon"},"entries":[
	  {"recordedAt":"2026-12-01T10:00:00Z","status":"ok","revision":7,"digest":"0123456789abcdef","layers":[{"layer":2,"drifted":1,"missing":2,"unknown":3,"invariantsFailed":1}]}]}`}
	code, out, errOut := runBP(t, hub, "drift", "history", "retail/lyon", "--limit", "5")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if hub.path != "/api/v1/drift/retail/sites/lyon/history?limit=5" {
		t.Errorf("asked %s", hub.path)
	}
	for _, want := range []string{"2026-12-01 10:00:00", "ok", "7", "3", "0123456789ab"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if code, out, _ = runBP(t, hub, "drift", "history", "retail/lyon/edge", "-o", "json"); code != 0 || !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Errorf("json: %d %s", code, out)
	}
	if hub.path != "/api/v1/drift/retail/sites/lyon/history?cluster=edge&limit=20" {
		t.Errorf("asked %s", hub.path)
	}
}

func TestDriftUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"drift"},
		{"drift", "list"},
		{"drift", "show"},
		{"drift", "show", "retail"},
		{"drift", "show", "retail/lyon/"},
		{"drift", "show", "a/b/c/d"},
		{"drift", "show", "retail/lyon", "--layer", "network"},
		{"drift", "show", "retail/lyon", "-o", "yaml"},
		{"drift", "history", "retail/lyon", "--limit", "0"},
		{"drift", "history", "retail"},
		{"drift", "history", "retail/lyon", "-o", "yaml"},
	} {
		if code, _, _ := runBP(t, &fakeHub{}, args...); code != 2 {
			t.Errorf("%v: code %d, want 2 (usage)", args, code)
		}
	}
}
