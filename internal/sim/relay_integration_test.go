//go:build integration

package sim

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
)

// recoveryTarget is the chaos test's bound (ADR-0019 §6): every node agent
// of a site is back online this soon after its relay is killed.
const recoveryTarget = 2 * time.Minute

// hubMetric reads one gauge from the hub's /metrics.
func hubMetric(t *testing.T, api, name string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, api+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[0] == name {
			v, _ := strconv.ParseFloat(f[1], 64)
			return int(v)
		}
	}
	return -1
}

func eventually(t *testing.T, what string, within time.Duration, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > within {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return time.Since(start)
}

// TestRelayChaos runs simulated sites through their relays against a real
// hub, kills one site's relay, and checks that all its node agents are back
// online (directly) within recoveryTarget, then back on the relay once it
// returns, while the hub holds about one connection per site.
func TestRelayChaos(t *testing.T) {
	api, tunnelURL := startHub(t)
	fleet := NewFleet(unique(t, "relay"), 2, 3)
	big := fleet.Sites[0] // a site with 20 node agents behind one relay
	big.NodeNames = nil
	for i := range 20 {
		big.NodeNames = append(big.NodeNames, fmt.Sprintf("node-%d", i+1))
	}
	s := &TunnelSink{
		HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", MinBackoff: 50 * time.Millisecond,
		Relay: true, RelayTimings: RelayTimings{ProbeInterval: 2 * time.Second, MinDirect: 5 * time.Second},
	}
	r := NewRunner(fleet, s, Options{})
	agents := r.Agents()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, agents, ready) }()
	<-ready
	if up := s.WaitConnected(ctx, time.Minute); up != len(agents) {
		t.Fatalf("%d of %d agents connected", up, len(agents))
	}
	took := eventually(t, "every agent on its site relay", time.Minute, func() bool { return s.Relayed() == len(agents) })
	t.Logf("all %d agents relayed after %s", len(agents), took.Round(time.Millisecond))
	if n := hubMetric(t, api, "bp_hub_relay_tunnels"); n != len(fleet.Sites) {
		t.Fatalf("hub holds %d relay tunnels for %d sites", n, len(fleet.Sites))
	}
	if n := hubMetric(t, api, "bp_hub_relayed_tunnels"); n != len(agents) {
		t.Fatalf("hub sees %d relayed tunnels, want %d", n, len(agents))
	}

	siteAgents := func(site string) (up, total int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for k, c := range s.clients {
			if strings.Contains(k, "/"+site+"/") {
				total++
				if c.Connected() {
					up++
				}
			}
		}
		return up, total
	}

	// Kill the big site's relay: every one of its agents is back online
	// within the target, directly.
	if !s.KillRelay(big.Name) {
		t.Fatal("no relay to kill")
	}
	killed := time.Now()
	eventually(t, "the site's agents notice", 30*time.Second, func() bool { up, _ := siteAgents(big.Name); return up < len(big.NodeNames)+1 })
	took = eventually(t, "every agent of the site back online", recoveryTarget, func() bool {
		up, total := siteAgents(big.Name)
		return up == total
	})
	t.Logf("relay killed: all %d agents of %s back online after %s (target %s)", len(big.NodeNames)+1, big.Name, time.Since(killed).Round(time.Millisecond), recoveryTarget)
	_ = took

	// The relay comes back: the agents return to it.
	if !s.RestoreRelay(ctx, big.Name) {
		t.Fatal("no relay to restore")
	}
	took = eventually(t, "every agent back on its relay", 90*time.Second, func() bool { return s.Relayed() == len(agents) })
	t.Logf("relay restored: all agents relayed again after %s", took.Round(time.Millisecond))
	eventually(t, "one relay tunnel per site at the hub", 30*time.Second, func() bool {
		return hubMetric(t, api, "bp_hub_relay_tunnels") == len(fleet.Sites)
	})

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("sink: %v", err)
	}
}

// TestTrustedRelayEndToEnd sets a fleet to trusted relays and checks that
// the site's node agents end up vouched for by their cluster agent relay,
// against a real hub.
func TestTrustedRelayEndToEnd(t *testing.T) {
	api, tunnelURL := startHub(t)
	fleet := NewFleet(unique(t, "trust"), 1, 5)
	pool, err := hubstore.Open(context.Background(), os.Getenv("BP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = (&hubstore.RelayTrust{Pool: pool}).Set(context.Background(), fleet.Name, hubstore.TrustTrusted, "test", ""); err != nil {
		t.Fatal(err)
	}
	s := &TunnelSink{
		HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", MinBackoff: 50 * time.Millisecond,
		Relay: true, RelayTimings: RelayTimings{ProbeInterval: 2 * time.Second, MinDirect: 5 * time.Second},
	}
	agents := NewRunner(fleet, s, Options{}).Agents()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, agents, ready) }()
	<-ready
	if up := s.WaitConnected(ctx, time.Minute); up != len(agents) {
		t.Fatalf("%d of %d agents connected", up, len(agents))
	}
	site := fleet.Sites[0].Name
	vouched := func() int {
		var n int
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM agent_state WHERE fleet_id = $1 AND site_id = $2 AND mode = 'node' AND path = 'vouched'`,
			fleet.Name, site).Scan(&n)
		return n
	}
	nodes := len(fleet.Sites[0].NodeNames)
	took := eventually(t, "every node agent vouched for by the trusted relay", time.Minute, func() bool { return vouched() == nodes && s.Connected() == len(agents) })
	t.Logf("%d node agents vouched for after %s", nodes, took.Round(time.Millisecond))
	var trust string
	if err = pool.QueryRow(context.Background(), `SELECT trust FROM site_relays WHERE fleet_id = $1 AND site_id = $2`, fleet.Name, site).Scan(&trust); err != nil || trust != "trusted" {
		t.Fatalf("site relay trust %q %v", trust, err)
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("sink: %v", err)
	}
}
