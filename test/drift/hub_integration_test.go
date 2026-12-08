//go:build integration

package drift

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// api is the hub's REST API as the dev token sees it.
type api struct {
	base string
}

func (a api) do(ctx context.Context, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+hubtest.DevToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 || out == nil {
		if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
			return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, data)
		}
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.Unmarshal(data, out)
}

// pushBaseline stores the dev fleet's baseline as fleet's first revision.
func (a api) pushBaseline(ctx context.Context, t *testing.T, fleet string) {
	t.Helper()
	files, err := Baseline(BaselineDir)
	if err != nil {
		t.Fatal(err)
	}
	type file struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	req := struct {
		Parent  int    `json:"parent"`
		Message string `json:"message"`
		Files   []file `json:"files"`
	}{Message: "the dev fleet's baseline"}
	for _, f := range files {
		content := strings.ReplaceAll(string(f.Data), "{fleet: "+Fleet, "{fleet: "+fleet)
		req.Files = append(req.Files, file{Path: f.Path, Content: content})
	}
	if code, err := a.do(ctx, http.MethodPost, "/api/v1/desired/"+fleet+"/revisions", req, nil); err != nil || code != http.StatusCreated {
		t.Fatalf("pushing the baseline: HTTP %d, %v", code, err)
	}
}

// stored is a target's current report as the API serves it.
type stored struct {
	Report *scenario.Report `json:"report"`
	Status string           `json:"status"`
	Digest string           `json:"digest"`
}

func targetPath(tg scenario.Target) string {
	return "/api/v1/drift/" + tg.Fleet + "/sites/" + tg.Site
}

// report reads tg's current report; nil if it has none yet.
func (a api) report(ctx context.Context, tg scenario.Target) (*stored, error) {
	var st stored
	code, err := a.do(ctx, http.MethodGet, targetPath(tg)+"?cluster="+url.QueryEscape(tg.Cluster), nil, &st)
	if err != nil || code == http.StatusNotFound || st.Report == nil {
		return nil, err
	}
	return &st, nil
}

// history is the digests of tg's past reports, newest first.
func (a api) history(ctx context.Context, tg scenario.Target) ([]string, error) {
	var h struct {
		Entries []struct {
			Digest string `json:"digest"`
		} `json:"entries"`
	}
	if _, err := a.do(ctx, http.MethodGet, targetPath(tg)+"/history?cluster="+url.QueryEscape(tg.Cluster), nil, &h); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(h.Entries))
	for _, e := range h.Entries {
		out = append(out, e.Digest)
	}
	return out, nil
}

// await polls every target until check passes for all of them, or until
// within; it returns the reports that passed and, per target, the last
// problems of those that didn't.
func (a api) await(ctx context.Context, targets []scenario.Target, within time.Duration, check func(scenario.Target, *stored) []string) (map[string]*stored, map[string][]string) {
	passed, problems := map[string]*stored{}, map[string][]string{}
	for deadline := time.Now().Add(within); ; {
		for _, tg := range targets {
			if passed[tg.Site] != nil {
				continue
			}
			st, err := a.report(ctx, tg)
			switch {
			case err != nil:
				problems[tg.Site] = []string{err.Error()}
			case st == nil:
				problems[tg.Site] = []string{"no report yet"}
			default:
				if p := check(tg, st); len(p) > 0 {
					problems[tg.Site] = p
				} else {
					passed[tg.Site] = st
					delete(problems, tg.Site)
				}
			}
		}
		if len(problems) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return passed, problems
		}
		hubtest.Sleep(ctx, 250*time.Millisecond)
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
	api     api
	catalog *scenario.Catalog
	sink    *sim.TunnelSink
	drv     *hubtest.Driver
	agents  map[string][]*sim.Agent // by site
}

// apply runs f on the driver (so churn and the scenario's changes leave in
// order) and sends the frames it returns.
func (s *hubSuite) apply(f func() ([]*agentv1.Frame, error)) {
	s.t.Helper()
	var err error
	s.drv.Call(s.ctx, func(ctx context.Context) {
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
	if err != nil {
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
	s := &hubSuite{t: t, ctx: ctx, api: api{base: "http://" + hub.HTTPAddr}, catalog: catalog(t), sink: hub.Sink(), agents: map[string][]*sim.Agent{}}
	s.api.pushBaseline(ctx, t, fleetName)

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
}

// cleanFleet waits for every site's clean report and returns its digest.
func (s *hubSuite) cleanFleet(targets []scenario.Target) map[string]string {
	began := time.Now()
	passed, problems := s.api.await(s.ctx, targets, 90*time.Second, func(tg scenario.Target, st *stored) []string {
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
	passed, problems := s.api.await(s.ctx, touched, detectWithin, func(tg scenario.Target, st *stored) []string {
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
		if st, err := s.api.report(s.ctx, tg); err != nil || st == nil || st.Digest != clean[tg.Site] {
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
	_, problems := s.api.await(s.ctx, touched, detectWithin, func(tg scenario.Target, st *stored) []string {
		if st.Digest != clean[tg.Site] {
			return append([]string{"reverted, but the report isn't the clean one"}, scenario.Check(st.Report, tg, s.catalog.Clean, nil)...)
		}
		return nil
	})
	fail(t, "revert", problems)
	for _, tg := range touched {
		h, err := s.api.history(s.ctx, tg)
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
