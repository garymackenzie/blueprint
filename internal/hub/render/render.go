package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// TargetID names a rendered target: a cluster, or a site's nodes that
// haven't joined one (Cluster empty). CLAUDE.md invariant 8.
type TargetID struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site"`
	Cluster string `json:"cluster,omitempty"`
}

// Status is whether a target rendered.
type Status string

// Render statuses.
const (
	// StatusOK: the target has a body to compare.
	StatusOK Status = "ok"
	// StatusInvalid: its documents don't merge cleanly. The drift engine
	// reports no drift for it (ADR-0024).
	StatusInvalid Status = "invalid"
)

// Invariant is an invariant enabled for a target (#32), with its effective
// parameters.
type Invariant struct {
	Params map[string]any `json:"params,omitempty"`
	// Severity is the operator's override of the rule's default severity;
	// empty keeps the default (ADR-0025).
	Severity string           `json:"severity,omitempty"`
	SetBy    desired.ScopeRef `json:"setBy"`
}

// Rendered is a target's checklist. It leaves out the target's site and
// cluster names, so targets with the same chain of documents have the same
// bytes and digest (ADR-0024).
type Rendered struct {
	// Scopes is the chain that produced it, most general first.
	Scopes []string `json:"scopes"`
	// Labels are the policy labels (blueprint.io/approval, ...).
	Labels    map[string]string `json:"labels,omitempty"`
	Items     []Item            `json:"items"`
	Unchecked []Unchecked       `json:"unchecked,omitempty"`
	// ExclusiveNamespaces: any object in them no item describes is drift.
	ExclusiveNamespaces []string             `json:"exclusiveNamespaces,omitempty"`
	Invariants          map[string]Invariant `json:"invariants,omitempty"`
}

// Problem is why a target is invalid, located in a document.
type Problem struct {
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	Path string `json:"path,omitempty"`
	Msg  string `json:"msg"`
}

// Result is one target's render.
type Result struct {
	ID     TargetID `json:"id"`
	Status Status   `json:"status"`
	// Digest is the hex SHA-256 of Body, or of Problems when invalid: the
	// drift engine skips a target whose digest and observed state are
	// unchanged.
	Digest string `json:"digest"`
	// Body is the canonical JSON of Rendered; nil when invalid.
	Body     json.RawMessage `json:"body,omitempty"`
	Problems []Problem       `json:"problems,omitempty"`
}

// Decode returns the result's body.
func (r Result) Decode() (*Rendered, error) {
	var out Rendered
	if err := json.Unmarshal(r.Body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Renderer renders the targets of one desired-state set. Targets whose
// chains hold the same documents share one render, since nothing else
// about a target goes into its body. Safe for concurrent use.
type Renderer struct {
	set  *desired.Set
	mu   sync.Mutex
	memo map[string]*memoEntry
}

type memoEntry struct {
	once sync.Once
	res  Result // ID unset
}

// NewRenderer returns a Renderer for set, which must have passed
// desired.NewSet and must not change.
func NewRenderer(set *desired.Set) *Renderer {
	return &Renderer{set: set, memo: map[string]*memoEntry{}}
}

// Render renders t. The result is deterministic: the same set and chain
// give the same bytes.
func (r *Renderer) Render(t desired.Target) Result {
	var sig []string
	for _, step := range r.set.Chain(t) {
		for _, d := range step {
			sig = append(sig, string(d.Kind)+"\x00"+d.Metadata.Site+"\x00"+d.Metadata.Name)
		}
	}
	key := strings.Join(sig, "\x01")
	r.mu.Lock()
	e, ok := r.memo[key]
	if !ok {
		e = &memoEntry{}
		r.memo[key] = e
	}
	r.mu.Unlock()
	e.once.Do(func() { e.res = render(r.set, t) })
	res := e.res
	res.ID = TargetID{Fleet: r.set.Fleet, Site: t.Site, Cluster: t.Cluster}
	return res
}

// Render renders one target of set without memoizing.
func Render(set *desired.Set, t desired.Target) Result {
	return NewRenderer(set).Render(t)
}

func render(set *desired.Set, t desired.Target) Result {
	eff, probs := set.Resolve(t)
	if len(probs) > 0 {
		ps := make([]Problem, 0, len(probs))
		for _, p := range probs {
			ps = append(ps, Problem{File: p.File, Line: p.Line, Col: p.Col, Path: p.Path.String(), Msg: p.Msg})
		}
		return Result{Status: StatusInvalid, Digest: digest(encode(ps)), Problems: ps}
	}
	body := encode(build(eff))
	return Result{Status: StatusOK, Digest: digest(body), Body: body}
}

// build makes a valid effective state's checklist.
func build(eff *desired.Effective) Rendered {
	b := newBuilder(eff)
	items, unchecked := b.build(&eff.Spec)
	out := Rendered{Scopes: eff.Scopes, Labels: eff.Labels, Items: items, Unchecked: unchecked}
	if out.Items == nil {
		out.Items = []Item{}
	}
	for _, a := range []*desired.Apps{eff.Spec.Operators, eff.Spec.Workloads} {
		if a == nil {
			continue
		}
		for ns, n := range a.Namespaces {
			if n.Exclusive != nil && *n.Exclusive && !slices.Contains(out.ExclusiveNamespaces, ns) {
				out.ExclusiveNamespaces = append(out.ExclusiveNamespaces, ns)
			}
		}
	}
	slices.Sort(out.ExclusiveNamespaces)
	for name, inv := range eff.Spec.Invariants {
		if inv == nil || inv.Remove {
			continue
		}
		if out.Invariants == nil {
			out.Invariants = map[string]Invariant{}
		}
		out.Invariants[name] = Invariant{Params: inv.Params, Severity: inv.Severity, SetBy: b.setBy(desired.Path{"invariants", name})}
	}
	return out
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
