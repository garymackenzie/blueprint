// Package render turns a target's effective desired state into items the
// drift engine (#33) compares with what agents report (ADR-0024): the
// reported key, the fields to check and how, ignore paths, fields no agent
// reports, and the scope behind each value.
//
// It is deterministic, does no I/O and must never call a model (ADR-0003,
// CLAUDE.md invariant 1); depguard's deterministic-core rule covers it.
package render

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// NodeGroup is the API group of what node agents report (the group of
// node.blueprint.dev/v1alpha1).
const NodeGroup = "node.blueprint.dev"

// Key identifies a reported object: API group, kind, namespace and name,
// not the API version or the agent's layer (ADR-0020).
type Key struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	// Name is empty for an item that selects objects by Match.
	Name string `json:"name,omitempty"`
}

// Nodes says which agent reports an item.
type Nodes string

// Where an item is checked.
const (
	// OnCluster items are reported by the target's cluster agent.
	OnCluster Nodes = ""
	// OnEachNode items are checked on every node agent of the target: its
	// cluster's nodes, or a site's nodes that haven't joined one.
	OnEachNode Nodes = "each"
)

// Hardware limits an item to nodes whose FirmwareStatus reports this vendor
// and model.
type Hardware struct {
	Vendor string `json:"vendor"`
	Model  string `json:"model"`
}

// Match selects reported firmware components by class and name, not by key.
type Match struct {
	Class string `json:"class"`
	// Name is a path.Match glob on the reported component name; empty
	// matches every component of the class.
	Name string `json:"name,omitempty"`
}

// Op is how an expected value is compared with the reported one.
type Op string

// Comparison operators.
const (
	// OpEqual: the reported value equals Value (as JSON).
	OpEqual Op = "equal"
	// OpVersion: Value is a version constraint as written, an exact version
	// or ">= version", compared in Order. When the reported value is a list
	// (a package's installed versions), one entry must satisfy it; an exact
	// version also matches a reported version-release[.arch].
	OpVersion Op = "version"
	// OpOneOf: the reported value equals one of Value's array entries.
	OpOneOf Op = "oneOf"
	// OpContainsAll: the reported value, a list or a whitespace-separated
	// string, contains every entry of Value's array.
	OpContainsAll Op = "containsAll"
	// OpImageTag: the reported container image's tag (before any digest)
	// equals Value.
	OpImageTag Op = "imageTag"
)

// Order is how versions are ordered for OpVersion.
type Order string

// Version orderings.
const (
	OrderRPM        Order = "rpm"
	OrderKubernetes Order = "kubernetes"
	OrderSemver     Order = "semver"
)

// Expect is one field to compare.
type Expect struct {
	// Path is the field in the reported body, in desired.Path text form. A
	// segment "name=x" on a list selects the item whose name is x.
	Path  string          `json:"path"`
	Op    Op              `json:"op"`
	Order Order           `json:"order,omitempty"`
	Value json.RawMessage `json:"value"`
	// From is the desired-state path that set the value; SetBy the scope
	// that won (desired.Set.Trace gives the whole chain).
	From  string           `json:"from"`
	SetBy desired.ScopeRef `json:"setBy"`
}

// Unchecked is a desired value no agent reports, so it can't be compared.
type Unchecked struct {
	From string `json:"from"`
	// Path is the field in the reported object, when it differs from From.
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`
}

// Item is one thing the drift engine checks.
type Item struct {
	Key      Key       `json:"key"`
	Match    *Match    `json:"match,omitempty"`
	Nodes    Nodes     `json:"nodes,omitempty"`
	Hardware *Hardware `json:"hardware,omitempty"`
	// Layer is the drift layer of the desired section that set the item,
	// whatever layer the agent reports the object under (ADR-0020).
	Layer  desired.Layer  `json:"layer"`
	Ensure desired.Ensure `json:"ensure"`
	Expect []Expect       `json:"expect,omitempty"`
	// Ignore lists reported fields not compared, in desired.Path text form.
	Ignore    []string    `json:"ignore,omitempty"`
	Unchecked []Unchecked `json:"unchecked,omitempty"`
	// NotReported says why the item can't be checked at all (its kind
	// isn't watched); empty when it can.
	NotReported string `json:"notReported,omitempty"`
	// From is the desired-state entry the item comes from; SetBy the most
	// specific scope that set anything in it.
	From  string           `json:"from"`
	SetBy desired.ScopeRef `json:"setBy"`
}

// sortKey orders items: by key, then hardware, match and source.
func (it *Item) sortKey() string {
	var hw, m string
	if it.Hardware != nil {
		hw = it.Hardware.Vendor + "/" + it.Hardware.Model
	}
	if it.Match != nil {
		m = it.Match.Class + "/" + it.Match.Name
	}
	return strings.Join([]string{it.Key.Group, it.Key.Kind, it.Key.Namespace, it.Key.Name, hw, m, it.From}, "\x00")
}

// Items turns an effective desired state into its items, and the desired
// entries that give no item because nothing reports them, both sorted, so
// the same effective state always gives the same result (ADR-0024).
func Items(eff *desired.Effective) ([]Item, []Unchecked) {
	return newBuilder(eff).build(&eff.Spec)
}

func (b *builder) build(s *desired.Spec) ([]Item, []Unchecked) {
	b.firmware(s.Firmware)
	b.os(s.OS)
	b.kubernetes(s.Kubernetes)
	b.cni(s.CNI, s.Kubernetes)
	b.csi(s.CSI)
	b.apps("operators", s.Operators)
	b.apps("workloads", s.Workloads)
	slices.SortFunc(b.items, func(x, y Item) int { return strings.Compare(x.sortKey(), y.sortKey()) })
	slices.SortFunc(b.unchecked, func(x, y Unchecked) int { return strings.Compare(x.From, y.From) })
	return b.items, b.unchecked
}

// builder collects items, looking up the scope behind each value.
type builder struct {
	explain map[string]desired.ScopeRef
	// best is, for every path with an explained value at or under it, the
	// most specific scope that set one.
	best      map[string]desired.ScopeRef
	items     []Item
	unchecked []Unchecked
}

func newBuilder(eff *desired.Effective) *builder {
	rank := map[string]int{}
	for i, s := range eff.Scopes {
		rank[s] = i
	}
	b := &builder{explain: eff.Explain, best: map[string]desired.ScopeRef{}}
	for text, ref := range eff.Explain {
		p, err := desired.ParsePath(text)
		if err != nil {
			continue // Resolve writes only paths it can parse
		}
		for n := len(p); n > 0; n-- {
			k := p[:n].String()
			if cur, ok := b.best[k]; !ok || rank[ref.Scope] > rank[cur.Scope] ||
				rank[ref.Scope] == rank[cur.Scope] && ref.Line > cur.Line {
				b.best[k] = ref
			}
		}
	}
	return b
}

// setBy is the scope that set p, or the most specific one that set
// something under it.
func (b *builder) setBy(p desired.Path) desired.ScopeRef {
	if ref, ok := b.explain[p.String()]; ok {
		return ref
	}
	return b.best[p.String()]
}

// item starts an item for the desired entry at from.
func (b *builder) item(key Key, layer desired.Layer, from desired.Path) *Item {
	return &Item{Key: key, Layer: layer, Ensure: desired.EnsurePresent, From: from.String(), SetBy: b.setBy(from)}
}

// expect adds a field to compare, set by the desired value at from.
func (b *builder) expect(it *Item, from desired.Path, path string, op Op, order Order, value any) {
	it.Expect = append(it.Expect, Expect{
		Path: path, Op: op, Order: order, Value: encode(value),
		From: from.String(), SetBy: b.setBy(from),
	})
}

func (b *builder) add(it *Item) { b.items = append(b.items, *it) }

// skip records a desired entry that gives no item.
func (b *builder) skip(from desired.Path, reason string) {
	b.unchecked = append(b.unchecked, Unchecked{From: from.String(), Reason: reason})
}

// encode is canonical JSON: sorted keys, no HTML escaping.
func encode(v any) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // plain data: can't fail
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
