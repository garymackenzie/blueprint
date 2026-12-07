package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// Control serves a running simulator's scenario endpoints (bp-sim
// --scenarios, ADR-0028): the catalogue and the simulated sites, and
// injecting or reverting a scenario on one site. It is lab-only and
// unauthenticated: the simulator is not a security boundary, so it is off
// by default and compose publishes the port on 127.0.0.1 only.
//
// So that a web page can't drive it from the operator's browser, every
// request needs the Header (a browser sends a custom header cross-origin
// only after a CORS preflight, which these endpoints never answer: CSRF),
// and a Host that is loopback or allowed with AllowHost (DNS rebinding).
type Control struct {
	catalog *Catalog
	targets map[string]Target       // by site
	agents  map[string][]*sim.Agent // by site
	apply   func(context.Context, func() ([]*agentv1.Frame, error)) error
	hosts   map[string]bool // allowed besides loopback

	mu       sync.Mutex
	injected map[string]map[string]bool // site → scenario IDs
}

// NewControl serves c for the sites of fleet whose agents a runner drives;
// apply runs a change on the runner's goroutine and sends its frames
// (sim.Runner.Apply).
func NewControl(c *Catalog, fleet *sim.Fleet, agents []*sim.Agent, apply func(context.Context, func() ([]*agentv1.Frame, error)) error) *Control {
	ctl := &Control{
		catalog: c, targets: map[string]Target{}, agents: map[string][]*sim.Agent{}, apply: apply,
		hosts: map[string]bool{}, injected: map[string]map[string]bool{},
	}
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

// Header must be on every control request, with the value "1".
const Header = "X-BP-Sim"

// AllowHost lets requests for host (a name or IP, as in the Host header,
// without the port) through besides loopback ones: bp-sim allows the host
// of its --http-addr. Call it before Register.
func (c *Control) AllowHost(host string) {
	c.hosts[normalHost(host)] = true
}

// Register adds the endpoints to mux.
func (c *Control) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios", c.guard(c.list))
	mux.HandleFunc("POST /scenarios/{id}/inject", c.guard(func(w http.ResponseWriter, r *http.Request) { c.change(w, r, true) }))
	mux.HandleFunc("POST /scenarios/{id}/revert", c.guard(func(w http.ResponseWriter, r *http.Request) { c.change(w, r, false) }))
}

// guard refuses requests without the Header or for a Host that isn't
// loopback or allowed.
func (c *Control) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = normalHost(host)
		switch {
		case r.Header.Get(Header) != "1":
			reply(w, http.StatusForbidden, map[string]string{"error": "want the header " + Header + ": 1"})
		case !c.hosts[host] && !loopbackHost(host):
			reply(w, http.StatusForbidden, map[string]string{"error": "host not allowed"})
		default:
			next(w, r)
		}
	}
}

func normalHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// LoopbackAddr says whether a listen address (host:port) only listens on
// loopback; an empty host (":9091") listens everywhere.
func LoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && loopbackHost(normalHost(host))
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
