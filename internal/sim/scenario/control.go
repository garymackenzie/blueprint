package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// Control serves a running simulator's scenario endpoints (bp-sim
// --scenarios, ADR-0028): the catalogue and the simulated sites, and
// injecting or reverting a scenario on one site. It is lab-only and
// unauthenticated: the simulator is not a security boundary, so it is off
// by default and compose publishes the port on 127.0.0.1 only.
type Control struct {
	catalog *Catalog
	targets map[string]Target       // by site
	agents  map[string][]*sim.Agent // by site
	apply   func(context.Context, func() ([]*agentv1.Frame, error)) error

	mu       sync.Mutex
	injected map[string]map[string]bool // site → scenario IDs
}

// NewControl serves c for the sites of fleet whose agents a runner drives;
// apply runs a change on the runner's goroutine and sends its frames
// (sim.Runner.Apply).
func NewControl(c *Catalog, fleet *sim.Fleet, agents []*sim.Agent, apply func(context.Context, func() ([]*agentv1.Frame, error)) error) *Control {
	ctl := &Control{catalog: c, targets: map[string]Target{}, agents: map[string][]*sim.Agent{}, apply: apply, injected: map[string]map[string]bool{}}
	for _, s := range fleet.Sites {
		ctl.targets[s.Name] = SiteTarget(s)
	}
	for _, a := range agents {
		site := a.Identity().GetSite()
		ctl.agents[site] = append(ctl.agents[site], a)
	}
	return ctl
}

// SiteTarget is a simulated site as a runner sees it.
func SiteTarget(s *sim.Site) Target {
	return Target{Fleet: s.Fleet, Site: s.Name, Cluster: s.Cluster, Labels: s.Labels(), Nodes: s.NodeNames}
}

// Listing is what GET /scenarios answers.
type Listing struct {
	Scenarios []Summary           `json:"scenarios"`
	Targets   []Target            `json:"targets"`
	Injected  map[string][]string `json:"injected"` // site → scenario IDs
}

// Summary is a catalogue entry in a Listing.
type Summary struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Layer Layer  `json:"layer"`
	Sites Sites  `json:"sites"`
	Real  bool   `json:"real"` // it has a variant for real sites
}

// Register adds the endpoints to mux.
func (c *Control) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios", c.list)
	mux.HandleFunc("POST /scenarios/{id}/inject", func(w http.ResponseWriter, r *http.Request) { c.change(w, r, true) })
	mux.HandleFunc("POST /scenarios/{id}/revert", func(w http.ResponseWriter, r *http.Request) { c.change(w, r, false) })
}

func (c *Control) list(w http.ResponseWriter, _ *http.Request) {
	out := Listing{Scenarios: []Summary{}, Targets: []Target{}, Injected: map[string][]string{}}
	for _, s := range c.catalog.Scenarios {
		out.Scenarios = append(out.Scenarios, Summary{ID: s.ID, Title: s.Title, Layer: s.Layer, Sites: s.Sites, Real: s.Real != nil})
	}
	for _, site := range slices.Sorted(maps.Keys(c.targets)) {
		out.Targets = append(out.Targets, c.targets[site])
	}
	c.mu.Lock()
	for site, ids := range c.injected {
		if len(ids) > 0 {
			out.Injected[site] = slices.Sorted(maps.Keys(ids))
		}
	}
	c.mu.Unlock()
	reply(w, http.StatusOK, out)
}

func (c *Control) change(w http.ResponseWriter, r *http.Request, inject bool) {
	s, ok := c.catalog.Get(r.PathValue("id"))
	if !ok {
		reply(w, http.StatusNotFound, map[string]string{"error": "no such scenario"})
		return
	}
	site := r.URL.Query().Get("site")
	t, ok := c.targets[site]
	switch {
	case site == "":
		reply(w, http.StatusBadRequest, map[string]string{"error": "want ?site="})
		return
	case !ok:
		reply(w, http.StatusNotFound, map[string]string{"error": "no such simulated site"})
		return
	case inject && !s.Want().Fits(t):
		reply(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("%s doesn't fit %s: it needs a site with %s and %d+ nodes", site, s.ID, labels(s.Sites.Profile), s.Sites.MinNodes)})
		return
	}
	op, verb := InjectSim, "inject"
	if !inject {
		op, verb = RevertSim, "revert"
	}
	var frames int
	err := c.apply(r.Context(), func() ([]*agentv1.Frame, error) {
		fs, err := op(s, c.agents[site])
		frames = len(fs)
		return fs, err
	})
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, sim.ErrInjection) {
			code = http.StatusConflict // already injected, or not injected
		}
		reply(w, code, map[string]string{"error": fmt.Sprintf("%s %s on %s: %v", verb, s.ID, site, err)})
		return
	}
	c.mu.Lock()
	if c.injected[site] == nil {
		c.injected[site] = map[string]bool{}
	}
	if inject {
		c.injected[site][s.ID] = true
	} else {
		delete(c.injected[site], s.ID)
	}
	c.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"scenario": s.ID, "site": site, "frames": frames})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
