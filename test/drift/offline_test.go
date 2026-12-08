package drift

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	hubdrift "github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/sim/scenario"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// offline is the offline tier: the baseline rendered per site and compared
// with the simulated agents' state by the pure drift engine.
type offline struct {
	t        *testing.T
	renderer *render.Renderer
	agents   map[string][]*sim.Agent // by site
	sites    map[string]*sim.Site
}

func newOffline(t *testing.T) (*offline, *sim.Fleet) {
	t.Helper()
	files, err := Baseline(BaselineDir)
	if err != nil {
		t.Fatal(err)
	}
	set, probs := desired.ParseFiles(files)
	if probs.Err() != nil {
		t.Fatalf("the baseline doesn't parse: %v", probs)
	}
	fl := NewFleet()
	o := &offline{t: t, renderer: render.NewRenderer(set), agents: map[string][]*sim.Agent{}, sites: map[string]*sim.Site{}}
	for _, s := range fl.Sites {
		o.agents[s.Name], o.sites[s.Name] = s.Agents(), s
	}
	return o, fl
}

// report compares one site and returns its report, as the API's JSON
// decodes, and its digest.
func (o *offline) report(site string) (*scenario.Report, string) {
	o.t.Helper()
	s := o.sites[site]
	var agents []invariants.Agent
	var objects []invariants.Object
	for _, a := range o.agents[site] {
		id := TargetOf(s).AgentID("cluster")
		mode := invariants.ModeCluster
		if n := a.Identity().GetNode(); n != "" {
			id, mode = TargetOf(s).AgentID(n), invariants.ModeNode
		}
		agents = append(agents, invariants.Agent{ID: id, Mode: mode, Synced: true})
		_, _, chunks := a.SnapshotChunks(1 << 20)
		for _, c := range chunks {
			for _, r := range c {
				k := r.GetKey()
				objects = append(objects, invariants.Object{
					Agent: id, APIVersion: k.GetApiVersion(), Kind: k.GetKind(), Namespace: k.GetNamespace(), Name: k.GetName(), Body: r.GetJson(),
				})
			}
		}
	}
	return o.compareDigest(TargetOf(s), agents, objects)
}

// compare renders tg and compares it with what agents report.
func (o *offline) compare(tg scenario.Target, agents []invariants.Agent, objects []invariants.Object) *scenario.Report {
	o.t.Helper()
	rep, _ := o.compareDigest(tg, agents, objects)
	return rep
}

func (o *offline) compareDigest(tg scenario.Target, agents []invariants.Agent, objects []invariants.Object) (*scenario.Report, string) {
	o.t.Helper()
	res := o.renderer.Render(desired.Target{Site: tg.Site, Cluster: tg.Cluster, SiteLabels: tg.Labels})
	if res.Status != render.StatusOK {
		o.t.Fatalf("%s doesn't render: %+v", tg, res.Problems)
	}
	rep, err := hubdrift.Compare(context.Background(), hubdrift.Input{
		Target: res.ID, Render: render.Stored{Result: res, Revision: 1}, View: invariants.NewView(agents, objects),
	})
	if err != nil {
		o.t.Fatalf("comparing %s: %v", tg, err)
	}
	raw, digest, err := rep.Encode()
	if err != nil {
		o.t.Fatal(err)
	}
	var out scenario.Report
	if err := json.Unmarshal(raw, &out); err != nil {
		o.t.Fatal(err)
	}
	return &out, digest
}

func catalog(t *testing.T) *scenario.Catalog {
	t.Helper()
	c, err := scenario.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// selectSites gives every scenario its own sites in the suite's fleet.
func selectSites(t *testing.T, c *scenario.Catalog, fl *sim.Fleet) map[string][]scenario.Target {
	t.Helper()
	var wants []scenario.Want
	for _, s := range c.Scenarios {
		wants = append(wants, s.Want())
	}
	var targets []scenario.Target
	for _, s := range fl.Sites {
		targets = append(targets, TargetOf(s))
	}
	picked, err := scenario.Select(wants, targets)
	if err != nil {
		t.Fatal(err)
	}
	return picked
}

// The suite's fleet has its own sites for every scenario, so the hub tier
// can inject them all at once.
func TestCatalogFitsTheFleet(t *testing.T) {
	t.Parallel()
	c := catalog(t)
	if len(c.Scenarios) == 0 {
		t.Fatal("empty catalogue")
	}
	selectSites(t, c, NewFleet())
}

// A clean fleet reports no drift and no failing invariant, only the
// expected unknowns.
func TestCleanFleetOffline(t *testing.T) {
	t.Parallel()
	o, fl := newOffline(t)
	c := catalog(t)
	for _, s := range fl.Sites {
		rep, _ := o.report(s.Name)
		if problems := scenario.Check(rep, TargetOf(s), c.Clean, nil); len(problems) > 0 {
			t.Errorf("clean %s (%v):\n  %s", s.Name, s.Labels(), strings.Join(problems, "\n  "))
		}
	}
}

// Each scenario gives exactly its entries on each of its sites, the same
// on both, and reverting it gives the clean report and state back.
func TestScenariosOffline(t *testing.T) {
	t.Parallel()
	c := catalog(t)
	_, fl := newOffline(t)
	picked := selectSites(t, c, fl)
	for _, sc := range c.Scenarios {
		t.Run(sc.ID, func(t *testing.T) {
			t.Parallel()
			o, _ := newOffline(t) // agents of its own: subtests run in parallel
			var signatures [][]string
			for _, tg := range picked[sc.ID] {
				agents := o.agents[tg.Site]
				clean, cleanDigest := o.report(tg.Site)
				hashes := stateHashes(agents)
				if _, err := scenario.InjectSim(sc, agents); err != nil {
					t.Fatal(err)
				}
				rep, _ := o.report(tg.Site)
				if problems := scenario.Check(rep, tg, c.Clean, &sc.Expect); len(problems) > 0 {
					t.Errorf("%s on %s (%v):\n  %s", sc.ID, tg.Site, tg.Labels, strings.Join(problems, "\n  "))
				}
				signatures = append(signatures, scenario.Signature(rep, tg))
				if _, err := scenario.RevertSim(sc, agents); err != nil {
					t.Fatal(err)
				}
				if after, digest := o.report(tg.Site); digest != cleanDigest {
					t.Errorf("%s on %s: reverted report differs from the clean one:\n%s", sc.ID, tg.Site, cmp.Diff(clean, after))
				}
				if diff := cmp.Diff(hashes, stateHashes(agents)); diff != "" {
					t.Errorf("%s on %s: revert didn't restore the agents' state (-before +after):\n%s", sc.ID, tg.Site, diff)
				}
			}
			for _, sig := range signatures[1:] {
				if diff := cmp.Diff(signatures[0], sig); diff != "" {
					t.Errorf("%s: same-profile sites give different drift (-first +other):\n%s", sc.ID, diff)
				}
			}
		})
	}
}

func stateHashes(agents []*sim.Agent) []string {
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		out = append(out, string(a.StateHash()))
	}
	return out
}
