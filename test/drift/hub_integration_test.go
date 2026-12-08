//go:build integration

package drift

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/sim/scenario"
	"github.com/garymackenzie/blueprint/test/hubtest"
)

// detectWithin is how soon the hub must report a scenario's drift (PLAN
// §6, P9: drift visible within a minute).
const detectWithin = 60 * time.Second

// pushBaseline stores the dev fleet's baseline as fleet's first revision.
func pushBaseline(ctx context.Context, t *testing.T, hubURL, fleet string) {
	t.Helper()
	files, err := Baseline(BaselineDir)
	if err != nil {
		t.Fatal(err)
	}
	type file struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	body := struct {
		Parent  int    `json:"parent"`
		Message string `json:"message"`
		Files   []file `json:"files"`
	}{Message: "the dev fleet's baseline"}
	for _, f := range files {
		content := strings.ReplaceAll(string(f.Data), "{fleet: "+Fleet, "{fleet: "+fleet)
		body.Files = append(body.Files, file{Path: f.Path, Content: content})
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/v1/desired/"+fleet+"/revisions", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+hubtest.DevToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("pushing the baseline: HTTP %d: %s", resp.StatusCode, msg)
	}
}

func fail(t *testing.T, what string, problems map[string][]string) {
	t.Helper()
	sites := make([]string, 0, len(problems))
	for s := range problems {
		sites = append(sites, s)
	}
	slices.Sort(sites)
	for _, s := range sites {
		t.Errorf("%s: %s:\n  %s", what, s, strings.Join(problems[s], "\n  "))
	}
}

// hubSuite is one run against the hub.
type hubSuite struct {
	t       *testing.T
	ctx     context.Context //nolint:containedctx // test-scoped
	hub     *scenario.Hub
	catalog *scenario.Catalog
	sink    *sim.TunnelSink
	drv     *hubtest.Driver
	agents  map[string][]*sim.Agent // by site
}

// send runs f on the driver (so churn and the scenario's changes leave in
// order) and sends the frames it returns: what sim.Runner.Apply does for
// bp-sim.
func (s *hubSuite) send(ctx context.Context, f func() ([]*agentv1.Frame, error)) error {
	var err error
	s.drv.Call(ctx, func(ctx context.Context) {
		var frames []*agentv1.Frame
		if frames, err = f(); err != nil {
			return
		}
		for _, fr := range frames {
			if err = s.sink.Send(ctx, fr); err != nil {
				return
			}
		}
	})
	return err
}

func (s *hubSuite) apply(f func() ([]*agentv1.Frame, error)) {
	s.t.Helper()
	if err := s.send(s.ctx, f); err != nil {
		s.t.Fatal(err)
	}
}

// The whole catalogue through a real hub: a clean simulated fleet over real
// tunnels (churn on) reports only the expected unknowns; every scenario,
// injected at once on sites of its own, is reported with exactly its
// entries within a minute while every other site stays as it was; and
// reverting gives every site its clean report back, with the inject and
// the revert in its history.
func TestScenariosThroughTheHub(t *testing.T) {
	dbURL := hubtest.DatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// A 5 s heartbeat: agents are stale after 15 s without one, which a
	// busy CI runner doesn't reach by accident.
	hub := hubtest.Start(t, dbURL, 5*time.Second, func(c *config.Config) {
		c.Drift.MinInterval = time.Second
	})
	fleetName := "drift" + hubtest.RandHex(t)
	fl := sim.NewFleetWith(fleetName, Sites, Seed, sim.FleetOptions{Clean: true})
	s := &hubSuite{
		t: t, ctx: ctx, catalog: catalog(t), sink: hub.Sink(), agents: map[string][]*sim.Agent{},
		hub: &scenario.Hub{URL: "http://" + hub.HTTPAddr, Token: hubtest.DevToken, Poll: 250 * time.Millisecond},
	}
	pushBaseline(ctx, t, s.hub.URL, fleetName)

	s.sink.Parallel = 32
	runner := sim.NewRunner(fl, s.sink, sim.Options{Tick: 250 * time.Millisecond, ChurnPerTick: 0.1, Seed: Seed})
	for _, a := range runner.Agents() {
		site := a.Identity().GetSite()
		s.agents[site] = append(s.agents[site], a)
	}
	g, gctx := errgroup.WithContext(ctx)
	s.ctx = gctx
	ready := make(chan struct{})
	g.Go(func() error { return s.sink.Run(gctx, runner.Agents(), ready) })
	defer func() {
		cancel()
		if err := g.Wait(); err != nil {
			t.Errorf("simulation: %v", err)
		}
	}()
	select {
	case <-ready:
	case <-gctx.Done():
		return // the deferred Wait reports why
	}
	if up := s.sink.WaitConnected(gctx, time.Minute); up != len(runner.Agents()) {
		t.Fatalf("%d of %d tunnels up", up, len(runner.Agents()))
	}
	s.drv = hubtest.NewDriver(runner, 250*time.Millisecond)
	g.Go(func() error { return s.drv.Run(gctx) })

	targets := make([]scenario.Target, 0, len(fl.Sites))
	for _, site := range fl.Sites {
		targets = append(targets, TargetOf(site))
	}
	clean := s.cleanFleet(targets)
	if t.Failed() {
		return
	}
	picked := selectSites(t, s.catalog, fl)
	injected := s.inject(targets, picked, clean)
	s.revert(picked, clean, injected)
	s.lab(fl, runner.Agents())
}

// lab runs what `bp-sim scenario clean-check` and `run` do on the dev
// fleet against this hub, through the simulator's control endpoints.
func (s *hubSuite) lab(fl *sim.Fleet, agents []*sim.Agent) {
	mux := http.NewServeMux()
	scenario.NewControl(s.catalog, fl, agents, s.send).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var out bytes.Buffer
	lab := &scenario.Lab{Catalog: s.catalog, Hub: s.hub, Sim: &scenario.Sim{URL: srv.URL}, Timeout: detectWithin, Out: &out}
	simulated, _ := s.catalog.DefaultSet()
	ids := make([]string, 0, len(simulated))
	for _, sc := range simulated {
		ids = append(ids, sc.ID)
	}
	began := time.Now()
	if err := lab.CleanCheck(s.ctx); err != nil {
		s.t.Errorf("clean-check: %v\n%s", err, out.String())
	} else if err := lab.Run(s.ctx, ids, false); err != nil {
		s.t.Errorf("run %v: %v\n%s", ids, err, out.String())
	}
	s.t.Logf("bp-sim scenario clean-check and run %v took %v", ids, time.Since(began).Round(time.Millisecond))
}

// cleanFleet waits for every site's clean report and returns its digest.
func (s *hubSuite) cleanFleet(targets []scenario.Target) map[string]string {
	began := time.Now()
	passed, problems := s.hub.Await(s.ctx, targets, 90*time.Second, func(tg scenario.Target, st *scenario.Stored) []string {
		return scenario.Check(st.Report, tg, s.catalog.Clean, nil)
	})
	fail(s.t, "clean fleet", problems)
	s.t.Logf("%d sites clean after %v", len(passed), time.Since(began).Round(time.Millisecond))
	digests := map[string]string{}
	for site, st := range passed {
		digests[site] = st.Digest
	}
	return digests
}

// inject puts every scenario on its sites at once and returns the digest
// each site reports with it.
func (s *hubSuite) inject(targets []scenario.Target, picked map[string][]scenario.Target, clean map[string]string) map[string]string {
	t := s.t
	want := map[string]*scenario.Scenario{} // by site
	var touched []scenario.Target
	s.apply(func() ([]*agentv1.Frame, error) {
		var all []*agentv1.Frame
		for _, sc := range s.catalog.Scenarios {
			for _, tg := range picked[sc.ID] {
				frames, err := scenario.InjectSim(sc, s.agents[tg.Site])
				if err != nil {
					return nil, fmt.Errorf("injecting %s on %s: %w", sc.ID, tg.Site, err)
				}
				all = append(all, frames...)
				want[tg.Site] = sc
				touched = append(touched, tg)
			}
		}
		return all, nil
	})
	began := time.Now()
	passed, problems := s.hub.Await(s.ctx, touched, detectWithin, func(tg scenario.Target, st *scenario.Stored) []string {
		return scenario.Check(st.Report, tg, s.catalog.Clean, &want[tg.Site].Expect)
	})
	for site, p := range problems {
		problems[site] = append([]string{want[site].ID + " not detected within " + detectWithin.String()}, p...)
	}
	fail(t, "scenario", problems)
	t.Logf("%d scenarios on %d sites detected after %v", len(s.catalog.Scenarios), len(passed), time.Since(began).Round(time.Millisecond))

	// Same-profile sites give the same drift.
	for _, sc := range s.catalog.Scenarios {
		var first []string
		for i, tg := range picked[sc.ID] {
			if passed[tg.Site] == nil {
				continue
			}
			sig := scenario.Signature(passed[tg.Site].Report, tg)
			if i == 0 {
				first = sig
			} else if !slices.Equal(first, sig) {
				t.Errorf("%s: %s and %s give different drift:\n  %v\n  %v", sc.ID, picked[sc.ID][0].Site, tg.Site, first, sig)
			}
		}
	}

	// Every other site is as it was.
	for _, tg := range targets {
		if want[tg.Site] != nil {
			continue
		}
		if st, err := s.hub.Report(s.ctx, tg); err != nil || st == nil || st.Digest != clean[tg.Site] {
			t.Errorf("untouched %s changed while the scenarios ran: %v", tg.Site, err)
		}
	}
	injected := map[string]string{}
	for site, st := range passed {
		injected[site] = st.Digest
	}
	return injected
}

// revert takes every scenario back off and checks each site's report and
// history.
func (s *hubSuite) revert(picked map[string][]scenario.Target, clean, injected map[string]string) {
	t := s.t
	var touched []scenario.Target
	s.apply(func() ([]*agentv1.Frame, error) {
		var all []*agentv1.Frame
		for _, sc := range s.catalog.Scenarios {
			for _, tg := range picked[sc.ID] {
				frames, err := scenario.RevertSim(sc, s.agents[tg.Site])
				if err != nil {
					return nil, fmt.Errorf("reverting %s on %s: %w", sc.ID, tg.Site, err)
				}
				all = append(all, frames...)
				touched = append(touched, tg)
			}
		}
		return all, nil
	})
	_, problems := s.hub.Await(s.ctx, touched, detectWithin, func(tg scenario.Target, st *scenario.Stored) []string {
		if st.Digest != clean[tg.Site] {
			return append([]string{"reverted, but the report isn't the clean one"}, scenario.Check(st.Report, tg, s.catalog.Clean, nil)...)
		}
		return nil
	})
	fail(t, "revert", problems)
	for _, tg := range touched {
		h, err := s.hub.History(s.ctx, tg)
		if err != nil {
			t.Fatal(err)
		}
		// Newest first: the clean report again, after the injected one.
		at := slices.Index(h, injected[tg.Site])
		if len(h) < 2 || h[0] != clean[tg.Site] || at < 1 {
			t.Errorf("%s: history %v, want the clean digest %s after the injected %s", tg.Site, h, clean[tg.Site], injected[tg.Site])
		}
	}
}
