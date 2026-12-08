package scenario

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// fakeReport is the report the hub would give t: the clean unknowns plus
// want's entries and invariants.
func fakeReport(t Target, clean *Clean, want *Expect) *Report {
	entries, failing, unknown := clean.Expected(t, want)
	rep := &Report{Entries: []ReportEntry{}}
	for _, e := range entries {
		var r ReportEntry
		n, _ := e.Layer.Number()
		r.Layer, r.State, r.Path, r.Expected, r.Actual, r.Reason, r.From = n, e.State, e.Path, e.Expected, e.Actual, e.Reason, e.From
		r.Resource.Agent, r.Resource.Kind, r.Resource.Namespace, r.Resource.Name = t.AgentID(e.Agent), e.Kind, e.Namespace, e.Name
		rep.Entries = append(rep.Entries, r)
	}
	for _, rule := range failing {
		rep.Invariants = append(rep.Invariants, ReportInvariant{Rule: rule, Status: "fail"})
	}
	for _, rule := range unknown {
		rep.Invariants = append(rep.Invariants, ReportInvariant{Rule: rule, Status: "unknown"})
	}
	return rep
}

// world is a fake dev fleet: a simulator with the control endpoints, a
// hub that reports what is injected, and kubectl on the real sites.
type world struct {
	t       *testing.T
	catalog *Catalog
	sim     *httptest.Server
	hub     *httptest.Server
	real    []Target

	mu       sync.Mutex
	onReal   map[string]string // kube context → scenario ID injected
	runs     []string          // kubectl calls
	failRun  string            // a kubectl verb that fails
	blind    string            // a scenario the hub never reports
	dirty    string            // a site that is never clean
	notReady bool              // the hub has no reports yet
	churn    bool              // a real site's digest changes with every report, as a live cluster's counts do
	stuck    bool              // revert steps on real sites leave the scenario in place
	reports  int
}

func newWorld(t *testing.T) *world {
	t.Helper()
	c, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, catalog: c, onReal: map[string]string{}}
	fl := sim.NewFleetWith("dev", 48, 1, sim.FleetOptions{Clean: true})
	var agents []*sim.Agent
	for _, s := range fl.Sites {
		agents = append(agents, s.Agents()...)
	}
	ctl := NewControl(c, fl, agents, func(_ context.Context, f func() ([]*agentv1.Frame, error)) error {
		_, err := f()
		return err
	})
	mux := http.NewServeMux()
	ctl.Register(mux)
	w.sim = httptest.NewServer(mux)
	t.Cleanup(w.sim.Close)
	w.real = []Target{{Fleet: "dev", Site: "real-0001", Cluster: "bp-dev-1", Labels: map[string]string{"source": "real"}}}
	targets := map[string]Target{w.real[0].Site: w.real[0]}
	for _, s := range fl.Sites {
		targets[s.Name] = SiteTarget(s)
	}
	hub := http.NewServeMux()
	hub.HandleFunc("GET /api/v1/drift/{fleet}/sites/{site}", func(rw http.ResponseWriter, r *http.Request) {
		tg, ok := targets[r.PathValue("site")]
		w.mu.Lock()
		notReady, dirty, blind, onReal := w.notReady, w.dirty, w.blind, w.onReal["k3d-"+tg.Cluster]
		w.reports++
		churn := w.churn && tg.Labels["source"] == "real"
		reports := w.reports
		w.mu.Unlock()
		if !ok || notReady || r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Get("cluster") != tg.Cluster {
			http.NotFound(rw, r)
			return
		}
		ls, err := (&Sim{URL: w.sim.URL}).List(r.Context())
		if err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
		var want *Expect
		state := "clean"
		if ids := ls.Injected[tg.Site]; len(ids) > 0 && ids[0] != blind {
			s, _ := c.Get(ids[0])
			want, state = &s.Expect, ids[0]
		}
		if onReal != "" && onReal != blind {
			s, _ := c.Get(onReal)
			want, state = &s.Real.Expect, onReal
		}
		rep := fakeReport(tg, c.Clean, want)
		if tg.Site == dirty {
			rep.Invariants = append(rep.Invariants, ReportInvariant{Rule: "no-privileged-pods", Status: "fail"})
			state = "dirty"
		}
		digest := tg.Site + "/" + state
		if churn {
			digest += "/" + strconv.Itoa(reports)
		}
		reply(rw, http.StatusOK, Stored{Report: rep, Status: "ok", Digest: digest})
	})
	w.hub = httptest.NewServer(hub)
	t.Cleanup(w.hub.Close)
	return w
}

// Run implements Kubectl: run steps inject the scenario they belong to,
// revert steps take it off.
func (w *world) Run(_ context.Context, kubeContext string, args []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runs = append(w.runs, kubeContext+" "+strings.Join(args, " "))
	if w.failRun != "" && slices.Contains(args, w.failRun) {
		return errors.New("kubectl failed")
	}
	for _, s := range w.catalog.Scenarios {
		if s.Real == nil {
			continue
		}
		for _, step := range s.Real.Steps {
			switch {
			case slices.Equal(step.Run, args):
				w.onReal[kubeContext] = s.ID
			case slices.Equal(step.Revert, args) && !w.stuck:
				delete(w.onReal, kubeContext)
			}
		}
	}
	return nil
}

func (w *world) lab(out *bytes.Buffer) *Lab {
	return &Lab{
		Catalog: w.catalog, Hub: &Hub{URL: w.hub.URL, Token: "tok", Poll: 5 * time.Millisecond}, Sim: &Sim{URL: w.sim.URL},
		Kubectl: w, Real: w.real, KubeContext: func(t Target) string { return "k3d-" + t.Cluster },
		Timeout: 500 * time.Millisecond, Out: out,
	}
}

func (w *world) injected() map[string][]string {
	w.t.Helper()
	ls, err := (&Sim{URL: w.sim.URL}).List(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return ls.Injected
}

func TestLabRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var out bytes.Buffer
	l := w.lab(&out)
	ctx := t.Context()
	if err := l.CleanCheck(ctx); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if err := l.Run(ctx, nil, false); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	simulated, real := w.catalog.DefaultSet()
	if got := strings.Count(out.String(), " detected "); got != len(simulated)+len(real) {
		t.Errorf("%d detected, want %d:\n%s", got, len(simulated)+len(real), out.String())
	}
	if len(simulated) != len(layers) || len(real) != 3 || len(w.onReal) != 0 || len(w.injected()) != 0 {
		t.Errorf("default set %d+%d; left %v and %v", len(simulated), len(real), w.onReal, w.injected())
	}
	// Three real scenarios on one real site: three waves, each one's steps
	// run then reverted.
	if len(w.runs) != 6 || !strings.HasPrefix(w.runs[0], "k3d-bp-dev-1 kubectl ") {
		t.Errorf("kubectl calls %q", w.runs)
	}
	if err := l.Run(ctx, nil, true); err != nil {
		t.Fatalf("--all: %v\n%s", err, out.String())
	}
	if err := l.Run(ctx, []string{"os-wrong-sysctl", "k8s-version-skew"}, false); err != nil {
		t.Fatalf("by ID: %v\n%s", err, out.String())
	}
}

func TestLabInjectRevert(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var out bytes.Buffer
	l := w.lab(&out)
	ctx := t.Context()
	if err := l.Inject(ctx, "os-wrong-sysctl", ""); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var site string
	for s, ids := range w.injected() {
		if slices.Contains(ids, "os-wrong-sysctl") {
			site = s
		}
	}
	if site == "" || !strings.Contains(out.String(), "--site "+site) {
		t.Fatalf("injected on %q:\n%s", site, out.String())
	}
	if err := l.Revert(ctx, "os-wrong-sysctl", site); err != nil || len(w.injected()) != 0 {
		t.Fatalf("revert: %v\n%s", err, out.String())
	}
	if err := l.Inject(ctx, "wl-wrong-image-digest", "real-0001"); err != nil || w.onReal["k3d-bp-dev-1"] != "wl-wrong-image-digest" {
		t.Fatalf("real inject: %v\n%s", err, out.String())
	}
	if err := l.Revert(ctx, "wl-wrong-image-digest", "real-0001"); err != nil || len(w.onReal) != 0 {
		t.Fatalf("real revert: %v\n%s", err, out.String())
	}
	if err := l.Inject(ctx, "os-wrong-sysctl", site); err != nil {
		t.Fatalf("on a named site: %v", err)
	}
	for name, err := range map[string]error{
		"unknown scenario":     l.Inject(ctx, "nope", ""),
		"revert without site":  l.Revert(ctx, "os-wrong-sysctl", ""),
		"no real variant":      l.Inject(ctx, "os-wrong-sysctl", "real-0001"),
		"unknown site":         l.Inject(ctx, "os-wrong-sysctl", "site-9999"),
		"run unknown scenario": l.Run(ctx, []string{"nope"}, false),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	l.Real = nil
	if err := func() error { _, real := w.catalog.DefaultSet(); _, err := l.plan(ctx, nil, real); return err }(); !errors.Is(err, ErrNoSites) {
		t.Errorf("real scenarios without real sites: %v", err)
	}
	out.Reset()
	if err := l.Run(ctx, nil, false); err != nil || !strings.Contains(out.String(), "the 3 real-site scenarios don't run") {
		t.Errorf("default set without real sites: %v\n%s", err, out.String())
	}
}

// TestLabRealChurn: a real cluster's report digest changes on its own (the
// objects each invariant checked come and go), so a real site counts as
// back to clean when its entries and verdicts are, whatever its digest.
func TestLabRealChurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.churn = true
	var out bytes.Buffer
	if err := w.lab(&out).Run(t.Context(), nil, false); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(w.onReal) != 0 || !strings.Contains(out.String(), "1 sites back to their clean reports") {
		t.Errorf("left %v, output:\n%s", w.onReal, out.String())
	}
}

func TestLabFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for name, tt := range map[string]struct {
		set  func(*world)
		run  func(*Lab) error
		want string
	}{
		"not clean":          {func(w *world) { w.dirty = "site-0001" }, func(l *Lab) error { return l.CleanCheck(ctx) }, "FAIL clean: site-0001"},
		"no reports":         {func(w *world) { w.notReady = true }, func(l *Lab) error { return l.CleanCheck(ctx) }, "no report yet"},
		"not detected":       {func(w *world) { w.blind = "os-wrong-sysctl" }, func(l *Lab) error { return l.Run(ctx, []string{"os-wrong-sysctl"}, false) }, "FAIL not detected"},
		"inject not seen":    {func(w *world) { w.blind = "os-wrong-sysctl" }, func(l *Lab) error { return l.Inject(ctx, "os-wrong-sysctl", "") }, "FAIL not detected"},
		"kubectl fails":      {func(w *world) { w.failRun = "set" }, func(l *Lab) error { return l.Inject(ctx, "wl-wrong-image-digest", "real-0001") }, ""},
		"dirty before a run": {func(w *world) { w.dirty = "real-0001" }, func(l *Lab) error { return l.Run(ctx, nil, false) }, "clean before injecting"},
		"real not reverted":  {func(w *world) { w.stuck, w.churn = true, true }, func(l *Lab) error { return l.Run(ctx, nil, false) }, "FAIL revert: real-0001"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			tt.set(w)
			var out bytes.Buffer
			if err := tt.run(w.lab(&out)); err == nil || !strings.Contains(out.String(), tt.want) {
				t.Errorf("%v, output:\n%s", err, out.String())
			}
		})
	}
}
