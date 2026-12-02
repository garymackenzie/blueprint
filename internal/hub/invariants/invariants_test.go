package invariants

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// testParams are the fake rules' params.
type testParams struct {
	Banned           []string `json:"banned"`
	ExceptNamespaces []string `json:"exceptNamespaces"`
}

func requireBanned(p testParams) error {
	if len(p.Banned) == 0 {
		return errors.New("banned: want at least one name")
	}
	return nil
}

// paramRule only decodes params; its Evaluate finds nothing.
func paramRule() Rule {
	return builtin[testParams]{
		info:     Info{ID: "param-rule", Description: "decodes params", Layer: desired.LayerWorkloads, Mode: ModeCluster, Severity: SeverityLow},
		required: requireBanned,
		eval:     func(View, testParams) Outcome { return Outcome{Empty: "nothing here"} },
	}
}

func TestOutcomeResult(t *testing.T) {
	t.Parallel()
	failure := Evidence{Agent: "a", Name: "p", Actual: "x"}
	missing := Evidence{Agent: "b", Note: "no report"}
	tests := []struct {
		name string
		do   func(o *Outcome)
		want Result
	}{
		{"pass", func(o *Outcome) { o.Check(); o.Check(); o.Except() }, Result{Status: StatusPass, Checked: 2, Excepted: 1}},
		{"only excepted", func(o *Outcome) { o.Except() }, Result{Status: StatusPass, Excepted: 1}},
		{"fail", func(o *Outcome) { o.Check(); o.Fail(failure); o.Fail(failure) }, Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{failure}}},
		{"fail outranks unknown", func(o *Outcome) { o.Check(); o.Fail(failure); o.Unknown(missing) }, Result{Status: StatusFail, Reason: "1 failing", Checked: 1, Evidence: []Evidence{failure}}},
		{"unknown", func(o *Outcome) { o.Check(); o.Unknown(missing) }, Result{Status: StatusUnknown, Reason: "1 could not be checked", Checked: 1, Evidence: []Evidence{missing}}},
		{"nothing checked", func(o *Outcome) { o.Empty = "no Pods reported" }, Result{Status: StatusUnknown, Reason: "no Pods reported"}},
		{"nothing checked, no reason given", func(*Outcome) {}, Result{Status: StatusUnknown, Reason: "nothing to check"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var o Outcome
			tt.do(&o)
			var got Result
			o.result(&got)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEvidenceIsBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", MaxValueBytes)
	var o Outcome
	for i := range MaxEvidence + 5 {
		o.Check()
		o.Fail(Evidence{Agent: "a", Name: fmt.Sprintf("p%02d", MaxEvidence+4-i), Actual: long})
	}
	o.Fail(Evidence{Agent: "a", Name: "p00", Actual: long}) // a duplicate is kept once
	var r Result
	o.result(&r)
	if len(r.Evidence) != MaxEvidence || r.Truncated != 5 {
		t.Fatalf("kept %d, truncated %d", len(r.Evidence), r.Truncated)
	}
	if r.Evidence[0].Name != "p00" || r.Evidence[1].Name != "p01" {
		t.Errorf("not sorted: %s, %s", r.Evidence[0].Name, r.Evidence[1].Name)
	}
	if a := r.Evidence[0].Actual; len(a) > MaxValueBytes || !strings.HasSuffix(a, "…") || !utf8.ValidString(a) {
		t.Errorf("actual not cut on a rune boundary: %d bytes", len(a))
	}
	if got := cut("short"); got != "short" {
		t.Errorf("cut(short) = %q", got)
	}
}

func TestParams(t *testing.T) {
	t.Parallel()
	r := paramRule()
	tests := []struct {
		name     string
		params   map[string]any
		complete bool
		want     any
		err      string
	}{
		{
			"merged lists decode",
			map[string]any{"banned": []any{"x"}, "exceptNamespaces": []any{"kube-system"}},
			true,
			testParams{Banned: []string{"x"}, ExceptNamespaces: []string{"kube-system"}},
			"",
		},
		{"partial params are fine in one document", nil, false, testParams{}, ""},
		{"required params when merged", nil, true, nil, "params: banned: want at least one name"},
		{"unknown key", map[string]any{"colour": "red"}, false, nil, `params: json: unknown field "colour"`},
		{"wrong type", map[string]any{"banned": "x"}, false, nil, "params: json: cannot unmarshal"},
		{"not JSON", map[string]any{"banned": func() {}}, false, nil, "params: json: unsupported type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := r.Params(tt.params, tt.complete)
			if tt.err != "" {
				if !errors.Is(err, ErrParams) || !strings.Contains(err.Error(), tt.err) {
					t.Errorf("err = %v; want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("params (-want +got):\n%s", diff)
			}
		})
	}
	if got := r.Evaluate(nil, "not params"); got.Empty != "params of the wrong type" {
		t.Errorf("wrong params type: %+v", got)
	}
	if got := r.Evaluate(nil, testParams{}); got.Empty != "nothing here" {
		t.Errorf("evaluate: %+v", got)
	}
}

func TestLibrary(t *testing.T) {
	t.Parallel()
	if _, err := NewLibrary(paramRule(), paramRule()); !errors.Is(err, ErrDuplicateRule) {
		t.Errorf("duplicate: %v", err)
	}
	l, err := NewLibrary(paramRule())
	if err != nil {
		t.Fatal(err)
	}
	if got := l.IDs(); !cmp.Equal(got, []string{"param-rule"}) {
		t.Errorf("IDs = %v", got)
	}
	var _ desired.InvariantChecker = l
	if err := l.CheckInvariant("param-rule", nil); err != nil {
		t.Errorf("partial params: %v", err) // other scopes may add banned
	}
	if err := l.CheckInvariant("param-rule", map[string]any{"banned": "x"}); !errors.Is(err, ErrParams) {
		t.Errorf("wrong type: %v", err)
	}
	if err := l.CheckInvariant("nope", nil); !errors.Is(err, ErrUnknownRule) || !strings.Contains(err.Error(), "known: param-rule") {
		t.Errorf("unknown rule: %v", err)
	}
}

func TestBuiltin(t *testing.T) {
	t.Parallel()
	if _, err := NewLibrary(builtinRules()...); err != nil {
		t.Fatal(err)
	}
	l := Builtin()
	for _, id := range l.IDs() {
		r, _ := l.Rule(id)
		info := r.Info()
		if info.ID != id || info.Description == "" || info.Layer == desired.LayerUnspecified ||
			!slices.Contains(desired.Severities, string(info.Severity)) || (info.Mode != ModeNode && info.Mode != ModeCluster) {
			t.Errorf("rule %s: incomplete info %+v", id, info)
		}
	}
}
