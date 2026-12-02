package cli

import (
	"strings"
	"testing"
)

func TestDesiredGitCommands(t *testing.T) {
	t.Parallel()
	status := `{"url":"https://git.example/r.git","branch":"main","path":"fleets/retail","direction":"both","interval":"1m0s",
"state":{"fleet":"retail","state":"invalid","last_commit":"0123456789abcdef","last_revision":4,"detail":{"git_tip":"fedcba9876543210","head":4,
"failed_commit":"fedcba9876543210","problems":[{"file":"sites/s1.yaml","line":4,"col":6,"path":"os.nope","msg":"unknown field"},{"msg":"rejected by root"}],
"pending":0,"message":"commit fedcba987654 can't be imported\u001b[2J","resolved":{"winner":"git","by":"root","at":"2026-12-02T10:00:00Z"}}}}`
	hub := &routeHub{routes: map[string]string{
		"/api/v1/desired/retail/git":         status,
		"/api/v1/desired/retail/git/resolve": `{"state":{"last_commit":"aaaabbbbccccdddd","last_revision":5}}`,
	}}
	code, out, errOut, _ := runWith(t, hub, nil, "", "desired", "git-status", "--fleet", "retail")
	for _, want := range []string{
		"retail: both, every 1m0s (https://git.example/r.git main:fleets/retail)", "state:   INVALID",
		"in sync: revision 4 = commit 0123456789ab", "refused: commit fedcba987654", "  sites/s1.yaml:4:6: os.nope: unknown field", "  rejected by root",
		`can't be imported\x1b[2J`, "last resolved: git won (root, 2026-12-02T10:00:00Z)",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("git-status %d: missing %q in\n%s%s", code, want, out, errOut)
		}
	}
	if code, out, _, _ = runWith(t, hub, nil, "", "desired", "git-status", "--fleet", "retail", "-o", "json"); code != 0 || !strings.Contains(out, `"failed_commit": "fedcba9876543210"`) {
		t.Errorf("json: %d %s", code, out)
	}
	if code, out, errOut, _ = runWith(t, hub, nil, "", "desired", "git-resolve", "--fleet", "retail", "--winner", "git"); code != 0 ||
		out != "retail: git won; revision 5 and commit aaaabbbbcccc match, and sync carries on\n" {
		t.Errorf("git-resolve: %d %q %q", code, out, errOut)
	}
	for _, args := range [][]string{
		{"desired", "git-status"},
		{"desired", "git-resolve", "--fleet", "retail"},
		{"desired", "git-resolve", "--winner", "git"},
		{"desired", "git-status", "--fleet", "retail", "-o", "yaml"},
	} {
		if code, _, _, _ = runWith(t, hub, nil, "", args...); code != 2 {
			t.Errorf("%q: %d, want a usage error", args, code)
		}
	}
	if code, _, errOut, _ = runWith(t, hub, nil, "", "desired", "git-status", "--fleet", "lab"); code != 1 {
		t.Errorf("unknown fleet: %d %q", code, errOut)
	}
}
