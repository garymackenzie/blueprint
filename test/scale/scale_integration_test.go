//go:build integration

package scale

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// settings of one run, from BP_SCALE_* (defaults: a quick run for every PR;
// the nightly workflow runs 2,000 sites with production timings).
type settings struct {
	sites     int
	seed      uint64
	cut       float64       // fraction of sites cut off
	tick      time.Duration // simulation tick
	churn     float64       // fraction of agents changing per tick
	heartbeat time.Duration // hub heartbeat
	lagWindow time.Duration
	outage    time.Duration
	modes     []Mode
	reportDir string
}

func env[T any](t *testing.T, key string, def T, parse func(string) (T, error)) T {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	out, err := parse(v)
	if err != nil {
		t.Fatalf("%s=%q: %v", key, v, err)
	}
	return out
}

func loadSettings(t *testing.T) settings {
	t.Helper()
	atoi := strconv.Atoi
	f64 := func(s string) (float64, error) { return strconv.ParseFloat(s, 64) }
	u64 := func(s string) (uint64, error) { return strconv.ParseUint(s, 10, 64) }
	modes := func(s string) ([]Mode, error) {
		var out []Mode
		for m := range strings.SplitSeq(s, ",") {
			switch strings.TrimSpace(m) {
			case "blackhole":
				out = append(out, Blackhole)
			case "reset":
				out = append(out, Reset)
			default:
				return nil, fmt.Errorf("unknown mode %q (blackhole, reset)", m)
			}
		}
		return out, nil
	}
	s := settings{
		sites:     env(t, "BP_SCALE_SITES", 30, atoi),
		seed:      env(t, "BP_SCALE_SEED", uint64(1), u64),
		cut:       env(t, "BP_SCALE_CUT", 0.1, f64),
		tick:      env(t, "BP_SCALE_TICK", time.Second, time.ParseDuration),
		churn:     env(t, "BP_SCALE_CHURN", 0.25, f64),
		heartbeat: env(t, "BP_SCALE_HEARTBEAT", time.Second, time.ParseDuration),
		lagWindow: env(t, "BP_SCALE_LAG_WINDOW", 20*time.Second, time.ParseDuration),
		outage:    env(t, "BP_SCALE_OUTAGE", 10*time.Second, time.ParseDuration),
		modes:     env(t, "BP_SCALE_MODES", []Mode{Blackhole, Reset}, modes),
		reportDir: os.Getenv("BP_SCALE_REPORT_DIR"),
	}
	if s.sites < 2 || s.cut <= 0 || s.cut >= 1 {
		t.Fatalf("need at least 2 sites and a cut fraction between 0 and 1: %+v", s)
	}
	return s
}

// raiseFileLimit lifts the soft open-file limit to the hard one: every
// simulated tunnel costs a file on each end, both in this process.
func raiseFileLimit(t *testing.T) {
	t.Helper()
	var l syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		t.Fatal(err)
	}
	l.Cur = l.Max
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		t.Logf("raising the open-file limit: %v", err)
	}
}

// scaleRun is one run's shared state.
type scaleRun struct {
	t        *testing.T
	ctx      context.Context //nolint:containedctx // test-scoped
	set      settings
	pool     *pgxpool.Pool
	fleet    string
	httpAddr string
	agents   []*sim.Agent
	cut      map[string]bool // cut-off sites
	router   *Router
	proxied  *sim.TunnelSink
	proxy    *Proxy
	drv      *driver
	report   *Report
}

func (s *scaleRun) read() map[string]Stored {
	s.t.Helper()
	st, err := ReadAgents(s.ctx, s.pool, s.fleet)
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

// waitInSync polls until every agent in want is in sync or within passes;
// it returns how long it took and the agents still out of sync.
func (s *scaleRun) waitInSync(want []*sim.Agent, within time.Duration, extra func(*sim.Agent, Stored) bool) (time.Duration, []*sim.Agent) {
	began := time.Now()
	left := want
	for {
		st := s.read()
		var still []*sim.Agent
		s.drv.call(s.ctx, func(context.Context) { // agents don't change while compared
			for _, a := range left {
				got, ok := st[HubAgentID(a.Identity())]
				if !InSync(a, got, ok) || (extra != nil && !extra(a, got)) {
					still = append(still, a)
				}
			}
		})
		left = still
		if len(left) == 0 || time.Since(began) > within || s.ctx.Err() != nil {
			return time.Since(began), left
		}
		time.Sleep(time.Second)
	}
}

func TestScale(t *testing.T) {
	dbURL := databaseURL(t)
	raiseFileLimit(t)
	set := loadSettings(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := hubstore.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	httpAddr, tunnelAddr := startHub(t, dbURL, set.heartbeat)
	proxy, err := NewProxy(ctx, "127.0.0.1:0", tunnelAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	fleetName := "scale" + randHex(t)
	fleet := sim.NewFleet(fleetName, set.sites, set.seed)
	cut := pickSites(fleet, set.cut, set.seed)
	router := &Router{Sinks: map[string]Sender{}, Agent: HubAgentID}
	runner := sim.NewRunner(fleet, router, sim.Options{Tick: set.tick, ChurnPerTick: set.churn, Seed: set.seed})
	sink := func(tunnel string) *sim.TunnelSink {
		return &sim.TunnelSink{
			HubURL: "http://" + httpAddr, TunnelURL: "wss://" + tunnel + "/v1/tunnel", DevToken: "scale-token",
			AllowInsecure: true, Parallel: 32,
		}
	}
	direct, proxied := sink(tunnelAddr), sink(proxy.Addr())
	router.Default = direct
	var directAgents, cutAgents []*sim.Agent
	for _, a := range runner.Agents() {
		if cut[a.Identity().GetSite()] {
			cutAgents = append(cutAgents, a)
			router.Sinks[a.Identity().GetSite()] = proxied
		} else {
			directAgents = append(directAgents, a)
		}
	}

	report := &Report{
		Sites: set.sites, Agents: len(runner.Agents()), Seed: set.seed, NATS: os.Getenv("BP_TEST_NATS_URL") != "",
		Started: time.Now(), Thresholds: DefaultThresholds,
	}
	defer func() {
		t.Log("\n" + report.Markdown())
		if set.reportDir != "" {
			if err := report.WriteFiles(set.reportDir); err != nil {
				t.Error(err)
			}
		}
		for _, f := range report.Failures {
			t.Error(f)
		}
	}()

	g, gctx := errgroup.WithContext(ctx)
	drv := &driver{runner: runner, tick: set.tick, do: make(chan func(context.Context)), churn: make(chan bool)}
	readyDirect, readyCut := make(chan struct{}), make(chan struct{})
	g.Go(func() error { return direct.Run(gctx, directAgents, readyDirect) })
	g.Go(func() error { return proxied.Run(gctx, cutAgents, readyCut) })
	defer func() {
		cancel()
		if err := g.Wait(); err != nil {
			t.Errorf("simulation: %v", err)
		}
	}()
	for _, ready := range []chan struct{}{readyDirect, readyCut} {
		select {
		case <-ready:
		case <-gctx.Done():
			return
		}
	}
	run := &scaleRun{
		t: t, ctx: gctx, set: set, pool: pool, fleet: fleetName, httpAddr: httpAddr, agents: runner.Agents(),
		cut: cut, router: router, proxied: proxied, proxy: proxy, drv: drv, report: report,
	}

	// Connect: every tunnel up, then every agent's state stored.
	th := time.Duration(report.Thresholds.ConnectWithin)
	upDirect := direct.WaitConnected(gctx, th)
	upCut := proxied.WaitConnected(gctx, th-time.Since(report.Started))
	report.ConnectedAfter = Duration(time.Since(report.Started))
	if upDirect+upCut < report.Agents {
		report.Fail("connect: only %d of %d tunnels up within %v", upDirect+upCut, report.Agents, th)
		return
	}
	g.Go(func() error { return drv.run(gctx) })
	_, left := run.waitInSync(run.agents, th-time.Since(report.Started), nil)
	report.SyncedAfter, report.Synced = Duration(time.Since(report.Started)), report.Agents-len(left)
	if len(left) > 0 {
		report.Fail("connect: %d of %d agents not in sync within %v", len(left), report.Agents, th)
		return
	}

	run.steadyLag()
	for _, m := range set.modes {
		run.disconnect(m, cutAgents)
	}
	run.settle()
}

// steadyLag measures delta lag over the lag window with the whole fleet
// connected, and checks no agent needed a resync meanwhile.
func (s *scaleRun) steadyLag() {
	before := s.read()
	droppedBefore := s.router.Default.Dropped() + s.proxied.Dropped()
	began := time.Now()
	s.router.Record(true)
	sleep(s.ctx, s.set.lagWindow)
	s.router.Record(false)
	sleep(s.ctx, 2*time.Second+2*s.set.heartbeat) // let the last deltas land
	stored, err := ReadStoredTimes(s.ctx, s.pool, s.fleet, began.Add(-time.Second))
	if err != nil {
		s.t.Fatal(err)
	}
	s.report.SetLag(s.set.lagWindow, MatchLag(s.router.Sent(), stored), s.router.Default.Dropped()+s.proxied.Dropped()-droppedBefore)
	s.report.SteadyResyncs = resynced(before, s.read(), nil)
}

// disconnect cuts the chosen sites off for the outage, changes every cut-off
// agent meanwhile, heals, and checks each resyncs while nobody else does.
func (s *scaleRun) disconnect(m Mode, cutAgents []*sim.Agent) {
	d := Disconnect{Mode: m.String(), Sites: len(s.cut), Agents: len(cutAgents), Outage: Duration(s.set.outage)}
	cutIDs := map[string]bool{}
	for _, a := range cutAgents {
		cutIDs[HubAgentID(a.Identity())] = true
	}
	before := s.read()
	droppedBefore := s.proxied.Dropped()
	began := time.Now()
	s.proxy.SetMode(m)
	s.drv.call(s.ctx, func(ctx context.Context) { d.ForcedChanges = s.change(ctx, cutAgents) })
	lowest := len(s.agents)
	for time.Since(began) < s.set.outage && s.ctx.Err() == nil {
		if n, err := hubTunnels(s.ctx, s.httpAddr); err == nil {
			lowest = min(lowest, n)
		}
		sleep(s.ctx, time.Second)
	}
	d.TunnelsDown = len(s.agents) - lowest
	healed := time.Now()
	s.proxy.SetMode(Pass)

	// Each cut-off agent: in sync again, from a snapshot taken after the heal.
	durations := make([]time.Duration, 0, len(cutAgents))
	left := cutAgents
	within := time.Duration(s.report.Thresholds.ResyncWithin)
	for len(left) > 0 && time.Since(healed) <= within && s.ctx.Err() == nil {
		sleep(s.ctx, time.Second)
		_, left = s.waitInSync(left, 0, func(_ *sim.Agent, st Stored) bool { return st.LastFullSync.After(healed) })
		for len(durations) < len(cutAgents)-len(left) {
			durations = append(durations, time.Since(healed))
		}
	}
	d.Resync, d.NotResynced = Summarize(durations), len(left)
	d.DeltasDropped = s.proxied.Dropped() - droppedBefore
	d.OthersResynced = resynced(before, s.read(), cutIDs)
	s.report.AddDisconnect(d)
}

// change makes one change on every agent in as (sent down its tunnel, which
// drops it or loses it in the cut) and returns how many changed.
func (s *scaleRun) change(ctx context.Context, as []*sim.Agent) int {
	n := 0
	for _, a := range as {
		_, _, chunks := a.SnapshotChunks(1)
		if len(chunks) == 0 || len(chunks[0]) == 0 {
			continue
		}
		k := chunks[0][0].GetKey()
		f, err := a.Drift(k.GetLayer(), k.GetKind(), k.GetNamespace(), k.GetName(), func(body map[string]any) {
			body["bp-scale-cut"] = time.Now().UnixNano()
		})
		if err != nil {
			s.t.Errorf("changing %s: %v", HubAgentID(a.Identity()), err)
			continue
		}
		if err := s.router.Send(ctx, f); err != nil {
			s.t.Errorf("sending %s: %v", HubAgentID(a.Identity()), err)
		}
		n++
	}
	return n
}

// settle stops churn and checks the whole fleet ends in sync.
func (s *scaleRun) settle() {
	select {
	case s.drv.churn <- false:
	case <-s.ctx.Done():
		return
	}
	took, left := s.waitInSync(s.agents, time.Duration(s.report.Thresholds.SettleWithin), nil)
	s.report.InSync, s.report.SettledAfter = len(s.agents)-len(left), Duration(took)
	if len(left) > 0 {
		ids := make([]string, 0, len(left))
		for _, a := range left[:min(5, len(left))] {
			ids = append(ids, HubAgentID(a.Identity()))
		}
		slices.Sort(ids)
		s.report.Fail("settle: %d of %d agents not in sync within %v, e.g. %s", len(left), len(s.agents), s.report.Thresholds.SettleWithin, strings.Join(ids, ", "))
	}
}
