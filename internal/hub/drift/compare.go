package drift

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Input is everything one comparison needs, read in one database snapshot.
type Input struct {
	Target render.TargetID
	// Render is the target's stored render: status ok, with its body.
	Render render.Stored
	// Checklist is Render prepared, when the caller has it (the service
	// keeps recent ones by digest); nil, or one of another digest, and
	// Compare prepares Render itself.
	Checklist *Checklist
	// View is the target's agents and what they report.
	View invariants.View
	// Library holds the invariant rules; nil uses invariants.Builtin().
	Library *invariants.Library
}

// ErrNotComparable means the render can't be compared: it is invalid, or
// its body doesn't decode.
var ErrNotComparable = errors.New("render not comparable")

// Compare checks every item of the target's checklist against what its
// agents report. It reads no clock and does no I/O; ctx only stops it
// between items. The same input gives the same report, byte for byte.
func Compare(ctx context.Context, in Input) (*Report, error) {
	list := in.Checklist
	if list == nil || list.digest != in.Render.Digest || in.Render.Status != render.StatusOK {
		var err error
		if list, err = Prepare(in.Render); err != nil {
			return nil, err
		}
	}
	c := newComparer(in, list)
	for i := range list.body.Items {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("comparing %v: %w", in.Target, err)
		}
		c.item(&list.body.Items[i])
	}
	c.exclusive()
	r := c.report()
	if err := c.invariants(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// invariants evaluates the rendered invariants (ADR-0025) into r: their
// results, and per layer the failures and the worst failed severity.
// Plain drift carries no severity (Q7).
func (c *comparer) invariants(ctx context.Context, r *Report) error {
	lib := c.in.Library
	if lib == nil {
		lib = invariants.Builtin()
	}
	t := invariants.Target{Fleet: c.in.Target.Fleet, Site: c.in.Target.Site, Cluster: c.in.Target.Cluster}
	rep, err := invariants.EvaluateConfig(ctx, lib, t, c.list.invariants, c.in.View)
	if err != nil {
		return fmt.Errorf("evaluating invariants for %v: %w", c.in.Target, err)
	}
	r.Invariants = rep.Results
	for _, res := range rep.Results {
		if res.Status != invariants.StatusFail {
			continue
		}
		i := slices.IndexFunc(r.Layers, func(l LayerSummary) bool { return l.Layer == res.Layer })
		if i < 0 {
			r.Layers = append(r.Layers, LayerSummary{Layer: res.Layer})
			slices.SortFunc(r.Layers, func(a, b LayerSummary) int { return cmp.Compare(a.Layer, b.Layer) })
			i = slices.IndexFunc(r.Layers, func(l LayerSummary) bool { return l.Layer == res.Layer })
		}
		l := &r.Layers[i]
		l.InvariantsFailed++
		if l.WorstSeverity == "" || severityRank(res.Severity) < severityRank(l.WorstSeverity) {
			l.WorstSeverity = res.Severity
		}
	}
	return nil
}

// severityRank orders severities, most severe first; an unknown one last.
func severityRank(s invariants.Severity) int {
	order := []invariants.Severity{invariants.SeverityCritical, invariants.SeverityHigh, invariants.SeverityMedium, invariants.SeverityLow}
	if i := slices.Index(order, s); i >= 0 {
		return i
	}
	return len(order)
}

// comparer holds one comparison's state.
type comparer struct {
	in        Input
	list      *Checklist
	obs       observed
	cluster   *invariants.Agent // the cluster agent compared; nil if none
	nodes     []invariants.Agent
	entries   []Entry
	layers    map[desired.Layer]*LayerSummary
	collapsed map[[3]string]bool // agent-level unknowns already listed
}

func newComparer(in Input, list *Checklist) *comparer {
	c := &comparer{in: in, list: list, layers: map[desired.Layer]*LayerSummary{}, collapsed: map[[3]string]bool{}}
	for _, a := range in.View.Agents() {
		switch a.Mode {
		case invariants.ModeNode:
			c.nodes = append(c.nodes, a)
		case invariants.ModeCluster:
			// The one cluster agent, or the freshest synced one if several.
			if c.cluster == nil || rankAgent(a) < rankAgent(*c.cluster) {
				c.cluster = &a
			}
		}
	}
	c.obs = index(in.View, c.cluster)
	for l, n := range list.unchecked {
		c.layer(l).Unchecked += n
	}
	return c
}

// rankAgent orders cluster agents: synced and fresh first.
func rankAgent(a invariants.Agent) int {
	r := 0
	if !a.Synced {
		r += 2
	}
	if a.Stale {
		r++
	}
	return r
}

func (c *comparer) layer(l desired.Layer) *LayerSummary {
	s, ok := c.layers[l]
	if !ok {
		s = &LayerSummary{Layer: l}
		c.layers[l] = s
	}
	return s
}

// count records one item's verdict on one agent.
func (c *comparer) count(l desired.Layer, s State) {
	ls := c.layer(l)
	switch s {
	case InSync:
		ls.InSync++
	case Drifted:
		ls.Drifted++
	case Missing:
		ls.Missing++
	case Unexpected:
		ls.Unexpected++
	case Unknown:
		ls.Unknown++
	}
}

// Fixed reasons, from code.
const (
	reasonNoClusterAgent = "no cluster agent reports for this target"
	reasonNoNodeAgent    = "no node agent reports for this target"
	reasonNotSynced      = "no complete report from this agent yet"
	reasonMalformed      = "malformed report"
	reasonBadChecklist   = "malformed checklist"
	reasonEnsureAbsent   = "desired state says it must not exist"
	reasonExclusive      = "in an exclusive namespace, and no desired entry describes it"
)

// unknownAgent records an item as unknown because a whole agent (or the
// target's lack of one) can't be read: one entry per agent, layer and
// reason, however many items it covers.
func (c *comparer) unknownAgent(it *render.Item, agent, reason string) {
	c.count(it.Layer, Unknown)
	k := [3]string{agent, fmt.Sprint(it.Layer), reason}
	if c.collapsed[k] {
		return
	}
	c.collapsed[k] = true
	c.entries = append(c.entries, Entry{Layer: it.Layer, State: Unknown, Resource: Resource{Agent: agent}, Reason: reason})
}

// whole records a verdict about a whole object (missing, unexpected, or
// unknown with a reason): counted, and listed unless in sync.
func (c *comparer) whole(it *render.Item, r Resource, s State, reason string) {
	c.count(it.Layer, s)
	if s != InSync {
		c.entries = append(c.entries, Entry{Layer: it.Layer, State: s, Resource: r, Reason: reason, From: it.From, SetBy: it.SetBy})
	}
}

func (c *comparer) item(it *render.Item) {
	if it.Nodes == render.OnEachNode {
		if len(c.nodes) == 0 {
			c.unknownAgent(it, "", reasonNoNodeAgent)
			return
		}
		for _, a := range c.nodes {
			if !a.Synced {
				c.unknownAgent(it, a.ID, reasonNotSynced)
				continue
			}
			c.nodeItem(it, a.ID)
		}
		return
	}
	switch {
	case c.cluster == nil:
		c.unknownAgent(it, "", reasonNoClusterAgent)
	case !c.cluster.Synced:
		c.unknownAgent(it, c.cluster.ID, reasonNotSynced)
	default:
		c.clusterItem(it, c.cluster.ID)
	}
}

func (c *comparer) clusterItem(it *render.Item, agent string) {
	r := Resource{Agent: agent, Group: it.Key.Group, Kind: it.Key.Kind, Namespace: it.Key.Namespace, Name: it.Key.Name}
	if it.NotReported != "" {
		c.whole(it, r, Unknown, it.NotReported)
		return
	}
	obj, found := c.obs.get(objKey{agent: agent, group: it.Key.Group, kind: it.Key.Kind, ns: it.Key.Namespace, name: it.Key.Name})
	visible, why := c.obs.covered(it.Key.Group, it.Key.Kind)
	c.verdict(it, r, obj, found, visible, why)
}

// verdict decides an item on one agent from whether its object is
// reported (found) and whether it would be if it existed (visible).
func (c *comparer) verdict(it *render.Item, r Resource, obj *observedObject, found, visible bool, why string) {
	switch {
	case it.Ensure == desired.EnsureAbsent && found:
		c.whole(it, r, Unexpected, reasonEnsureAbsent)
	case found:
		c.count(it.Layer, c.fields(it, r, obj))
	case !visible:
		c.whole(it, r, Unknown, why)
	case it.Ensure == desired.EnsureAbsent:
		c.whole(it, r, InSync, "")
	default:
		c.whole(it, r, Missing, "")
	}
}

// fields compares an item's expected fields with a reported object, one
// drifted entry per differing field, and returns the item's verdict for
// the caller to count.
func (c *comparer) fields(it *render.Item, r Resource, obj *observedObject) State {
	if !obj.ok() {
		c.entries = append(c.entries, Entry{Layer: it.Layer, State: Unknown, Resource: r, Reason: reasonMalformed, From: it.From, SetBy: it.SetBy})
		return Unknown
	}
	state := InSync
	for _, ch := range c.list.checks[it] {
		f := ch.f
		switch {
		case !ch.ok:
			c.entries = append(c.entries, Entry{Layer: it.Layer, State: Unknown, Resource: r, Path: f.Path, Reason: reasonBadChecklist, From: f.From, SetBy: f.SetBy})
			state = worse(state, Unknown)
			continue
		case ch.ignored:
			continue
		}
		got, found := obj.field(ch.path)
		if !found {
			if why := unreadableField(it.Key, obj.raw, ch.path); why != "" {
				c.entries = append(c.entries, c.entry(it, r, f, Unknown, nil, why))
				state = worse(state, Unknown)
				continue
			}
		}
		if found && f.matches(got) {
			continue
		}
		c.entries = append(c.entries, c.entry(it, r, f, Drifted, got, ""))
		state = worse(state, Drifted)
	}
	return state
}

// worse is the item's verdict once a field adds s: drift beats unknown.
func worse(cur, s State) State {
	if cur == Drifted || s == Drifted {
		return Drifted
	}
	return s
}

// entry is a field's finding; actual is JSON null when got is nil.
func (c *comparer) entry(it *render.Item, r Resource, f field, s State, got any, reason string) Entry {
	e := Entry{Layer: it.Layer, State: s, Resource: r, Path: f.Path, Op: f.Op, Order: f.Order, Reason: reason, From: f.From, SetBy: f.SetBy}
	var cutE, cutA bool
	e.Expected, cutE = capValue(f.Value)
	if s == Drifted {
		e.Actual, cutA = encodeValue(got)
	}
	e.Truncated = cutE || cutA
	return e
}

// exclusive lists objects in exclusive namespaces that no item describes
// (ADR-0026): unexpected, unless owned by another object or always there.
func (c *comparer) exclusive() {
	exclusive := c.list.body.ExclusiveNamespaces
	if len(exclusive) == 0 || c.cluster == nil || !c.cluster.Synced {
		return
	}
	for _, gk := range c.obs.kinds() {
		if gk[0] == summaryGroup {
			continue
		}
		c.obs.each(c.cluster.ID, gk[0], gk[1], func(o *observedObject) {
			if !slices.Contains(exclusive, o.key.ns) || c.list.described[objKey{group: o.key.group, kind: o.key.kind, ns: o.key.ns, name: o.key.name}] ||
				alwaysThere[o.key.group+"/"+o.key.kind+"/"+o.key.name] || o.owned() {
				return
			}
			l := cmp.Or(c.list.nsLayers[o.key.ns], desired.LayerWorkloads)
			c.count(l, Unexpected)
			c.entries = append(c.entries, Entry{
				Layer: l, State: Unexpected, Reason: reasonExclusive,
				Resource: Resource{Agent: o.key.agent, Group: o.key.group, Kind: o.key.kind, Namespace: o.key.ns, Name: o.key.name},
			})
		})
	}
}

// alwaysThere are objects Kubernetes creates in every namespace
// (group/kind/name): never unexpected.
var alwaysThere = map[string]bool{
	"/ConfigMap/kube-root-ca.crt": true,
}

// report assembles the sorted, capped report.
func (c *comparer) report() *Report {
	r := &Report{
		Target: c.in.Target, Engine: EngineVersion, Revision: c.in.Render.Revision, Render: c.in.Render.Digest,
		Agents: []AgentStatus{}, Layers: []LayerSummary{}, Entries: c.entries, Invariants: []invariants.Result{},
	}
	for _, a := range c.in.View.Agents() {
		r.Agents = append(r.Agents, AgentStatus{ID: a.ID, Mode: a.Mode, Synced: a.Synced, Stale: a.Stale})
		r.Stale = r.Stale || a.Stale // compared on its last report (Q2)
	}
	for _, l := range c.layers {
		r.Layers = append(r.Layers, *l)
	}
	slices.SortFunc(r.Layers, func(a, b LayerSummary) int { return cmp.Compare(a.Layer, b.Layer) })
	slices.SortFunc(r.Entries, compareEntries)
	r.Entries = slices.CompactFunc(r.Entries, func(a, b Entry) bool { return compareEntries(a, b) == 0 })
	if len(r.Entries) > MaxEntries {
		r.Entries, r.Truncated = r.Entries[:MaxEntries], len(r.Entries)-MaxEntries
	}
	if r.Entries == nil {
		r.Entries = []Entry{}
	}
	return r
}

// compareEntries orders entries by layer (bottom-up), state (real drift
// first), resource, path, then everything else.
func compareEntries(a, b Entry) int {
	return cmp.Or(
		cmp.Compare(a.Layer, b.Layer),
		cmp.Compare(rank(a.State), rank(b.State)),
		slices.Compare(
			[]string{a.Resource.Agent, a.Resource.Group, a.Resource.Kind, a.Resource.Namespace, a.Resource.Name, a.Path, a.Reason, a.From},
			[]string{b.Resource.Agent, b.Resource.Group, b.Resource.Kind, b.Resource.Namespace, b.Resource.Name, b.Path, b.Reason, b.From}),
		strings.Compare(string(a.Expected), string(b.Expected)),
		strings.Compare(string(a.Actual), string(b.Actual)),
	)
}

// rank orders states in a report: real drift before unknowns, so the cap
// never hides drift behind them.
func rank(s State) int {
	return slices.Index([]State{Drifted, Missing, Unexpected, Unknown}, s)
}
