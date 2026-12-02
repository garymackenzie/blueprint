package invariants

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Status is a rule's verdict for a target.
type Status string

// Statuses (ADR-0025).
const (
	// StatusPass: every subject was checked and none failed.
	StatusPass Status = "pass"
	// StatusFail: at least one subject breaks the rule.
	StatusFail Status = "fail"
	// StatusUnknown: no failure, but something couldn't be checked, or
	// there was nothing at all to check. Never counted as a pass.
	StatusUnknown Status = "unknown"
)

// Severity is how bad a failure is. Code and the desired state set it;
// never a model (CLAUDE.md invariant 3).
type Severity string

// Severities, most severe first; the same values as desired.Severities.
const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

// Mode is the kind of agent a rule reads from.
type Mode string

// Agent modes.
const (
	ModeNode    Mode = "node"
	ModeCluster Mode = "cluster"
)

// EngineVersion changes whenever a rule's verdict for the same input can
// change, so stored reports and fingerprints from another version are
// recomputed rather than compared.
const EngineVersion = 1

// Evidence bounds (ADR-0025).
const (
	// MaxEvidence is the most evidence items a result keeps; the rest are
	// counted in Result.Truncated.
	MaxEvidence = 20
	// MaxValueBytes bounds each evidence string.
	MaxValueBytes = 256
)

// Info describes a rule.
type Info struct {
	ID          string
	Description string
	Layer       desired.Layer
	// Mode is the agents the rule reads: their staleness marks the result.
	Mode     Mode
	Severity Severity // the default
}

// Rule is one invariant. Built-in rules are Go code; a rule backed by a
// policy language would implement the same interface (ADR-0025).
type Rule interface {
	Info() Info
	// Params decodes params strictly: an unknown key or a wrong type is
	// an error. complete says the params are merged from every scope, so
	// required params must be present.
	Params(params map[string]any, complete bool) (any, error)
	// Evaluate checks the rule over v with params from Params.
	Evaluate(v View, params any) Outcome
}

// Evidence is one subject that failed or couldn't be checked. Every value
// comes from observed state: untrusted text, never markup or a prompt.
type Evidence struct {
	Agent     string `json:"agent"` // fleet/site/cluster/node
	Kind      string `json:"kind,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	Path      string `json:"path,omitempty"` // the field, e.g. "spec.containers[app].securityContext.privileged"
	Actual    string `json:"actual,omitempty"`
	Expected  string `json:"expected,omitempty"`
	Note      string `json:"note,omitempty"` // why it couldn't be checked
}

// Result is one rule's verdict for a target.
type Result struct {
	Rule     string        `json:"rule"`
	Layer    desired.Layer `json:"layer"`
	Severity Severity      `json:"severity"`
	Status   Status        `json:"status"`
	Reason   string        `json:"reason,omitempty"`
	// Checked counts the subjects checked; Excepted those skipped by an
	// exception param.
	Checked   int        `json:"checked"`
	Excepted  int        `json:"excepted,omitempty"`
	Evidence  []Evidence `json:"evidence,omitempty"`
	Truncated int        `json:"truncated,omitempty"`
	// Stale says an agent the rule reads from hasn't been heard from
	// recently: the verdict is on its last report.
	Stale  bool              `json:"stale,omitempty"`
	Source *desired.ScopeRef `json:"source,omitempty"` // the scope that enabled the rule
}

// Report is every enabled rule's result for one target, sorted by rule.
// Its JSON encoding is deterministic.
type Report struct {
	Fleet   string   `json:"fleet"`
	Site    string   `json:"site"`
	Cluster string   `json:"cluster,omitempty"`
	Engine  int      `json:"engine"`
	Results []Result `json:"results"`
}

// Outcome collects a rule's findings as it evaluates.
type Outcome struct {
	fails, unknowns   []Evidence
	checked, excepted int
	// Empty is the reason when nothing was checked or excepted, e.g.
	// "no Pods reported".
	Empty string
}

// Check records that one subject (a node, a pod) was checked.
func (o *Outcome) Check() { o.checked++ }

// Fail records one way a checked subject breaks the rule; a pod with two
// privileged containers fails twice.
func (o *Outcome) Fail(e Evidence) { o.fails = append(o.fails, e) }

// Unknown records a subject that couldn't be checked.
func (o *Outcome) Unknown(e Evidence) { o.unknowns = append(o.unknowns, e) }

// Except records a subject skipped by an exception.
func (o *Outcome) Except() { o.excepted++ }

// result fills r's verdict from o.
func (o *Outcome) result(r *Result) {
	r.Checked, r.Excepted = o.checked, o.excepted
	switch {
	case len(o.fails) > 0:
		r.Evidence, r.Truncated = bound(o.fails)
		r.Status, r.Reason = StatusFail, fmt.Sprintf("%d failing", len(r.Evidence)+r.Truncated)
	case len(o.unknowns) > 0:
		r.Evidence, r.Truncated = bound(o.unknowns)
		r.Status, r.Reason = StatusUnknown, fmt.Sprintf("%d could not be checked", len(r.Evidence)+r.Truncated)
	case o.checked == 0 && o.excepted == 0:
		r.Status, r.Reason = StatusUnknown, o.Empty
		if r.Reason == "" {
			r.Reason = "nothing to check"
		}
	default:
		r.Status = StatusPass
	}
}

// bound cuts evidence strings, sorts, drops duplicates and keeps at most
// MaxEvidence, returning how many it dropped beyond that.
func bound(ev []Evidence) ([]Evidence, int) {
	for i := range ev {
		e := &ev[i]
		for _, s := range []*string{&e.Agent, &e.Kind, &e.Namespace, &e.Name, &e.Path, &e.Actual, &e.Expected, &e.Note} {
			*s = cut(*s)
		}
	}
	key := func(e Evidence) []string {
		return []string{e.Agent, e.Kind, e.Namespace, e.Name, e.Path, e.Actual, e.Expected, e.Note}
	}
	slices.SortFunc(ev, func(a, b Evidence) int { return slices.Compare(key(a), key(b)) })
	ev = slices.Compact(ev)
	if len(ev) > MaxEvidence {
		return ev[:MaxEvidence], len(ev) - MaxEvidence
	}
	return ev, 0
}

// cut shortens s to at most MaxValueBytes, on a rune boundary.
func cut(s string) string {
	if len(s) <= MaxValueBytes {
		return s
	}
	s = strings.ToValidUTF8(s[:MaxValueBytes-len("…")], "")
	return s + "…"
}

// ErrParams means an invariant's params are malformed.
var ErrParams = errors.New("params")

// decodeParams decodes params into a P strictly: through JSON, so the
// merged state's float64 numbers and []any lists decode into typed fields.
func decodeParams[P any](params map[string]any) (P, error) {
	var p P
	if len(params) == 0 {
		return p, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return p, fmt.Errorf("%w: %w", ErrParams, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%w: %w", ErrParams, err)
	}
	return p, nil
}

// builtin is a Go rule with params P.
type builtin[P any] struct {
	info Info
	// required checks merged params (a required list is set, a version
	// parses); nil when there is nothing to check.
	required func(P) error
	eval     func(View, P) Outcome
}

func (b builtin[P]) Info() Info { return b.info }

func (b builtin[P]) Params(params map[string]any, complete bool) (any, error) {
	p, err := decodeParams[P](params)
	if err != nil {
		return nil, err
	}
	if complete && b.required != nil {
		if err := b.required(p); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrParams, err)
		}
	}
	return p, nil
}

func (b builtin[P]) Evaluate(v View, params any) Outcome {
	p, ok := params.(P)
	if !ok {
		return Outcome{Empty: "params of the wrong type"}
	}
	return b.eval(v, p)
}

// Library is a set of rules by ID.
type Library struct {
	rules map[string]Rule
}

// ErrDuplicateRule means two rules have the same ID.
var ErrDuplicateRule = errors.New("duplicate rule")

// NewLibrary returns a library of rules.
func NewLibrary(rules ...Rule) (*Library, error) {
	l := &Library{rules: map[string]Rule{}}
	for _, r := range rules {
		id := r.Info().ID
		if _, dup := l.rules[id]; dup {
			return nil, fmt.Errorf("%w %q", ErrDuplicateRule, id)
		}
		l.rules[id] = r
	}
	return l, nil
}

// Builtin is the built-in rule library (ADR-0025). TestBuiltin checks
// that no two built-in rules share an ID.
func Builtin() *Library {
	l := &Library{rules: map[string]Rule{}}
	for _, r := range builtinRules() {
		l.rules[r.Info().ID] = r
	}
	return l
}

// builtinRules lists the built-in rules.
func builtinRules() []Rule {
	return []Rule{
		secureBootEnabled(), firmwareComponentsHealthy(),
		kernelMinVersion(), osReleaseAllowed(), osRollbackAvailable(),
		kubernetesVersionSkew(), namespacesPodSecurity(),
		noPrivilegedPods(), noHostNamespaces(), imagesFromAllowedRegistries(), containersHaveLimits(),
	}
}

// Rule returns the rule with id.
func (l *Library) Rule(id string) (Rule, bool) {
	r, ok := l.rules[id]
	return r, ok
}

// IDs lists the rules' IDs, sorted.
func (l *Library) IDs() []string {
	ids := make([]string, 0, len(l.rules))
	for id := range l.rules {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ErrUnknownRule means an invariant names no rule in the library.
var ErrUnknownRule = errors.New("unknown invariant")

// CheckInvariant implements desired.InvariantChecker: name is a rule and
// params, as one document writes them, decode.
func (l *Library) CheckInvariant(name string, params map[string]any) error {
	r, ok := l.Rule(name)
	if !ok {
		return fmt.Errorf("%w %q; known: %s", ErrUnknownRule, name, strings.Join(l.IDs(), ", "))
	}
	_, err := r.Params(params, false)
	return err
}
