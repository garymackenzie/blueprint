package scenario

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func report(t *testing.T, raw string) *Report {
	t.Helper()
	var r Report
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

const (
	piUnknown = `{"layer":1,"state":"unknown","resource":{"agent":"dev/s1/edge-1/node-1"},"reason":"no inventory"}`
	sysctl    = `{"layer":2,"state":"drifted","resource":{"agent":"dev/s1/edge-1/node-1","group":"node.blueprint.dev","kind":"Sysctl","name":"vm.swappiness"},` +
		`"path":"configured","expected":"10","actual":"60","from":"os.sysctls[vm.swappiness].value","setBy":{"scope":"Global"}}`
)

func TestCheck(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{"os-wrong-sysctl.yaml": sysctlYAML, "clean.yaml": cleanYAML})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := c.Get("os-wrong-sysctl")
	pi := target("s1", map[string]string{"hardware": "Raspberry Pi"}, "node-1")
	hpe := target("s1", map[string]string{"hardware": "HPE"}, "node-1")
	inv := func(rule, status string) string { return `{"rule":"` + rule + `","status":"` + status + `"}` }
	rep := func(entries []string, invariants ...string) *Report {
		return report(t, `{"target":{"fleet":"dev","site":"s1","cluster":"edge-1"},"entries":[`+strings.Join(entries, ",")+
			`],"invariants":[`+strings.Join(invariants, ",")+`]}`)
	}
	tests := []struct {
		name   string
		rep    *Report
		target Target
		want   *Expect
		errs   []string // substrings of each problem, in order
	}{
		{"clean pi", rep([]string{piUnknown}, inv("secure-boot-enabled", "unknown"), inv("no-privileged-pods", "pass")), pi, nil, nil},
		{"clean hpe", rep(nil, inv("secure-boot-enabled", "pass")), hpe, nil, nil},
		{"scenario on pi", rep([]string{piUnknown, sysctl}, inv("secure-boot-enabled", "unknown")), pi, &s.Expect, nil},
		{"drift on a clean site", rep([]string{sysctl}), hpe, nil, []string{"unexpected entry: os drifted dev/s1/edge-1/node-1 Sysctl /vm.swappiness"}},
		{"scenario not detected", rep(nil), hpe, &s.Expect, []string{"missing entry: os drifted dev/s1/edge-1/node-1 Sysctl"}},
		{"wrong actual", rep([]string{strings.Replace(sysctl, `"actual":"60"`, `"actual":"61"`, 1)}), hpe, &s.Expect, []string{"unexpected entry", "missing entry"}},
		{"wrong from", rep([]string{strings.Replace(sysctl, `os.sysctls`, `os.other`, 1)}), hpe, &s.Expect, []string{"unexpected entry", "missing entry"}},
		{"wrong layer", rep([]string{strings.Replace(sysctl, `"layer":2`, `"layer":3`, 1)}), hpe, &s.Expect, []string{"unexpected entry: kubernetes drifted", "missing entry: os drifted"}},
		{"unknown missing on pi", rep(nil, inv("secure-boot-enabled", "unknown")), pi, nil, []string{"missing entry: firmware unknown dev/s1/edge-1/node-1"}},
		{"new unknown", rep([]string{piUnknown}), hpe, nil, []string{"unexpected entry: firmware unknown"}},
		{"invariant fails", rep(nil, inv("no-privileged-pods", "fail")), hpe, nil, []string{"failing invariants [no-privileged-pods], want []"}},
		{"invariant should fail", rep(nil), hpe, &Expect{Invariants: []string{"no-privileged-pods"}}, []string{"failing invariants [], want [no-privileged-pods]"}},
		{"unknown invariant missing", rep([]string{piUnknown}), pi, nil, []string{"unknown invariants [], want [secure-boot-enabled]"}},
		{"truncated", report(t, `{"truncated":3}`), hpe, nil, []string{"3 entries truncated"}},
		{"stale", report(t, `{"stale":true}`), hpe, nil, []string{"stale"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Check(tt.rep, tt.target, c.Clean, tt.want)
			if len(got) != len(tt.errs) {
				t.Fatalf("problems %q, want %d", got, len(tt.errs))
			}
			for i, sub := range tt.errs {
				if !strings.Contains(got[i], sub) {
					t.Errorf("problem %q, want it to contain %q", got[i], sub)
				}
			}
		})
	}
}

func TestSignature(t *testing.T) {
	t.Parallel()
	a := report(t, `{"entries":[`+sysctl+`,`+piUnknown+`,{"layer":6,"state":"unexpected","resource":{"agent":"dev/s1/edge-1/","kind":"Deployment","namespace":"retail","name":"debug"}}],`+
		`"invariants":[{"rule":"no-privileged-pods","status":"fail"},{"rule":"x","status":"pass"}]}`)
	b := report(t, strings.ReplaceAll(`{"entries":[{"layer":6,"state":"unexpected","resource":{"agent":"dev/s1/edge-1/","kind":"Deployment","namespace":"retail","name":"debug"}},`+sysctl+`],`+
		`"invariants":[{"rule":"no-privileged-pods","status":"fail"}]}`, "dev/s1/", "dev/s2/"))
	sa, sb := Signature(a, target("s1", nil)), Signature(b, target("s2", nil))
	if diff := cmp.Diff(sa, sb); diff != "" {
		t.Fatalf("same drift on two sites (-s1 +s2):\n%s", diff)
	}
	if len(sa) != 3 || !strings.Contains(sa[1], " node-1 ") || !strings.Contains(strings.Join(sa, "\n"), " cluster Deployment") {
		t.Fatalf("signature %q", sa)
	}
}

func TestTargetAgentID(t *testing.T) {
	t.Parallel()
	tg := target("s1", nil)
	if tg.AgentID("cluster") != "dev/s1/edge-1/" || tg.AgentID("node-2") != "dev/s1/edge-1/node-2" || tg.AgentID("") != "" || tg.String() != "dev/s1/edge-1" {
		t.Fatal(tg.AgentID("cluster"), tg.AgentID("node-2"))
	}
}
