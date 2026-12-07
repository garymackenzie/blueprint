package sim

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/agent/relay"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

// TunnelSink sends simulated agents' frames to a real hub (#20). Each
// simulated agent runs the real agent's identity manager (register with a
// lab hub, collect, renew) and its own mutual-TLS tunnel client. It exists
// for development and load tests; it is not an agent.
type TunnelSink struct {
	// HubURL is the hub's machine API, e.g. http://hub:8080 (lab, with
	// AllowInsecure) or https://hub.example.com.
	HubURL string
	// TunnelURL is the gateway, e.g. wss://hub:8443/v1/tunnel.
	TunnelURL string
	// DevToken is the hub's dev API token, used to create one registration
	// token per simulated site.
	DevToken string
	// HubCA, if set, is trusted for the hub (otherwise system roots plus the
	// pinned root from registration, as on a real agent).
	HubCA []byte
	// AllowInsecure permits a plain-http HubURL (labs).
	AllowInsecure bool
	// StateDir keeps each simulated agent's key and certificate, so a
	// restarted simulator resumes the same identities (the hub holds a
	// re-registration with a new key for review, as it would a cloned disk).
	// Empty keeps them in memory: every run then needs a new fleet name.
	StateDir string
	// Parallel bounds concurrent requests to the hub's machine API. Default 16.
	Parallel int
	// MinBackoff overrides the tunnel clients' reconnect backoff floor (tests).
	MinBackoff time.Duration
	// ChunkSize is resources per snapshot chunk (default 100).
	ChunkSize int
	// Relay runs a site relay in each simulated cluster agent and sends the
	// site's node agents through it (ADR-0019); RelayTimings shortens the
	// path's probe and minimum-direct times for tests.
	Relay        bool
	RelayTimings RelayTimings
	// RegisterThroughRelay, with Relay, sends registration and renewal the
	// way a real agent does: through the relay path (ADR-0022). It needs an
	// https HubURL. NoDirect refuses node agents' direct dials to the hub's
	// API and gateway, as at a site where only the relay reaches the hub.
	RegisterThroughRelay bool
	NoDirect             bool
	Log                  *slog.Logger

	mu      sync.Mutex
	clients map[string]*tunnel.Client // by simulated identity key
	relays  map[string]*simRelay      // by site, with Relay
	paths   map[string]*relay.Path    // by simulated identity key, with Relay
	dropped atomic.Uint64
	sent    atomic.Uint64
	blocked atomic.Uint64 // direct dials refused (NoDirect)
	renew   chan struct{} // closed by RenewNow
}

func simKey(id *agentv1.Identity) string {
	return strings.Join([]string{id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode()}, "/")
}

// Run starts every agent's identity manager and tunnel and keeps them going
// until ctx ends. ready is closed once every agent has been set up (not
// necessarily connected); use WaitConnected for that.
func (s *TunnelSink) Run(ctx context.Context, agents []*Agent, ready chan<- struct{}) error {
	if s.Parallel < 1 {
		s.Parallel = 16
	}
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	idc, err := identity.NewClient(s.HubURL, s.HubCA, s.AllowInsecure)
	if err != nil {
		return err
	}
	var roots *x509.CertPool
	if len(s.HubCA) > 0 {
		roots = x509.NewCertPool()
		roots.AppendCertsFromPEM(s.HubCA)
	}
	tokens, err := s.siteTokens(ctx, idc.HTTP, agents)
	if err != nil {
		return err
	}
	if err = s.importInventory(ctx, idc.HTTP, agents); err != nil {
		return err
	}
	hub := &limitedHub{Hub: idc, slots: make(chan struct{}, s.Parallel)}

	g, gctx := errgroup.WithContext(ctx)
	var failed atomic.Int64
	clients := make(map[string]*tunnel.Client, len(agents))
	// Every agent's tunnel client and tool server (the real agent's, which
	// answers the hub's MCP calls) are built before anything starts, so a
	// failure here leaves nothing running.
	servers := make([]*tools.Server, len(agents))
	relays, paths := map[string]*simRelay{}, map[string]*relay.Path{}
	for i, a := range agents {
		c := &tunnel.Client{
			URL: s.TunnelURL, RootCAs: roots, Version: "bp-sim", Log: s.Log, MinBackoff: s.MinBackoff,
			State: agentState{a, s.chunkSize()},
		}
		clients[simKey(a.Identity())] = c
		ts, toolsErr := tools.New(tools.Config{
			Tools: toolsFor(a, time.Now), Version: "bp-sim", Log: s.Log,
			Send: func(ctx context.Context, m *agentv1.McpMessage) error {
				return c.SendNow(ctx, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: m}})
			},
		})
		if toolsErr != nil {
			return fmt.Errorf("tool server for %s: %w", simKey(a.Identity()), toolsErr)
		}
		c.OnFrame = func(ctx context.Context, f *agentv1.Frame) { ts.HandleFrame(ctx, f) }
		c.OnSessionEnd = ts.Reset
		c.Capabilities = ts.Capabilities()
		servers[i] = ts
		if s.Relay {
			r, p := s.useRelay(a, c)
			paths[simKey(a.Identity())] = p
			if r != nil {
				relays[a.Identity().GetSite()] = r
			}
		}
	}
	hubs, err := s.registrationHubs(hub, agents, paths)
	if err != nil {
		return err
	}
	defer startRelays(gctx, g, relays, paths)()
	for i, a := range agents {
		c, ts := clients[simKey(a.Identity())], servers[i]
		g.Go(func() error { return ts.Run(gctx) })
		m := &identity.Manager{
			Store: s.store(a), Hub: hubs[i], Mode: a.Mode(), Token: tokens[a.Identity().GetSite()],
			Facts: simFacts(a), Log: s.Log, Backoff: identity.Backoff{Min: time.Second, Max: 10 * time.Second},
			OnIdentity: func(st identity.State) { c.SetCredentials(credentials(st, len(s.HubCA) > 0)) },
			Sleep:      s.sleep,
		}
		g.Go(func() error {
			if r := relays[a.Identity().GetSite()]; r != nil && a.Mode() == agentv1.AgentMode_AGENT_MODE_CLUSTER {
				waitListening(gctx, r) // its Hello reports the relay's address
			}
			return c.Run(gctx)
		})
		g.Go(func() error {
			// Run only returns early on an unrecoverable error (e.g. a held
			// re-registration): that agent stops, the rest of the fleet runs on.
			if runErr := m.Run(gctx); gctx.Err() == nil {
				failed.Add(1)
				s.Log.ErrorContext(gctx, "simulated agent stopped", "agent", simKey(a.Identity()), "err", runErr)
			}
			return nil
		})
	}
	s.mu.Lock()
	s.clients, s.relays, s.paths = clients, relays, paths
	s.mu.Unlock()
	close(ready)
	err = g.Wait()
	if n := failed.Load(); n > 0 && int(n) == len(agents) {
		return fmt.Errorf("all %d simulated agents stopped: see the log", n)
	}
	return err
}

func (s *TunnelSink) store(a *Agent) identity.KeyStore {
	if s.StateDir == "" {
		return &memStore{}
	}
	id := a.Identity()
	return identity.FileStore{Dir: filepath.Join(s.StateDir, id.GetFleet(), id.GetSite(), orDash(id.GetCluster()), orDash(id.GetNode()))}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// simFacts are what a simulated machine reports: its node name as hostname
// and a stable serial, or its cluster name for a cluster agent.
func simFacts(a *Agent) func() identity.Facts {
	id := a.Identity()
	if a.Mode() == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return func() identity.Facts { return identity.Facts{Cluster: id.GetCluster()} }
	}
	sum := sha256.Sum256([]byte(simKey(id)))
	f := identity.Facts{Hostname: id.GetNode(), Serial: "SIM" + hex.EncodeToString(sum[:8])}
	return func() identity.Facts { return f }
}

// credentials turns an identity state into tunnel credentials, trusting the
// pinned root for the gateway as a real agent does without BP_HUB_CA.
func credentials(st identity.State, haveCA bool) tunnel.Credentials {
	id, mode, _ := st.Identity()
	raw := make([][]byte, len(st.Chain))
	for i, c := range st.Chain {
		raw[i] = c.Raw
	}
	cr := tunnel.Credentials{
		Certificate: tls.Certificate{Certificate: raw, PrivateKey: st.Key, Leaf: st.Chain[0]},
		Identity:    id, Mode: mode,
	}
	if !haveCA {
		cr.HubRoots = x509.NewCertPool()
		cr.HubRoots.AddCert(st.Chain[len(st.Chain)-1])
	}
	return cr
}

// WaitConnected waits until every tunnel is up, ctx ends or timeout passes,
// and returns how many are up.
func (s *TunnelSink) WaitConnected(ctx context.Context, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		n, all := s.Connected(), s.total()
		if (all > 0 && n == all) || time.Now().After(deadline) {
			return n
		}
		select {
		case <-ctx.Done():
			return n
		case <-tick.C:
		}
	}
}

func (s *TunnelSink) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// Connected counts agents whose tunnel is up.
func (s *TunnelSink) Connected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.clients {
		if c.Connected() {
			n++
		}
	}
	return n
}

// Sent and Dropped count frames forwarded and frames dropped because the
// agent's tunnel was down.
func (s *TunnelSink) Sent() uint64 { return s.sent.Load() }

// Dropped counts frames not sent because the agent's tunnel was down.
func (s *TunnelSink) Dropped() uint64 { return s.dropped.Load() }

// Send implements Sink. Hello, heartbeats and snapshots are the tunnel
// client's own job (it sends a snapshot whenever the hub asks), so the
// runner's are skipped; deltas go down the agent's tunnel, and are dropped
// (counted) while it is down.
func (s *TunnelSink) Send(ctx context.Context, f *agentv1.Frame) error {
	switch f.GetBody().(type) {
	case *agentv1.Frame_Hello, *agentv1.Frame_Heartbeat, *agentv1.Frame_Snapshot:
		return nil
	}
	s.mu.Lock()
	c := s.clients[simKey(f.GetOrigin())]
	s.mu.Unlock()
	if c == nil {
		return fmt.Errorf("no tunnel for %s", simKey(f.GetOrigin()))
	}
	if err := c.Send(ctx, f); err != nil {
		s.dropped.Add(1)
		if !errors.Is(err, tunnel.ErrNotConnected) {
			s.Log.DebugContext(ctx, "frame not sent", "agent", simKey(f.GetOrigin()), "err", err)
		}
		return nil
	}
	s.sent.Add(1)
	return nil
}

// siteTokens creates one short-lived registration token per simulated site
// (lab hub, dev API). Agents that already have an identity don't use theirs.
// hc is the identity client's HTTP client: same trust, timeout and no
// redirects (the dev token must not follow one).
func (s *TunnelSink) siteTokens(ctx context.Context, hc *http.Client, agents []*Agent) (map[string]string, error) {
	out := map[string]string{}
	for _, a := range agents {
		id := a.Identity()
		if _, ok := out[id.GetSite()]; ok {
			continue
		}
		tok, err := s.createToken(ctx, hc, id.GetFleet(), id.GetSite())
		if err != nil {
			return nil, err
		}
		out[id.GetSite()] = tok
		s.labelSite(ctx, hc, id.GetFleet(), id.GetSite(), a.SiteLabels())
	}
	return out, nil
}

func (s *TunnelSink) createToken(ctx context.Context, hc *http.Client, fleet, site string) (string, error) {
	body, err := json.Marshal(map[string]any{"fleet": fleet, "site": site, "description": "bp-sim", "expires_in": "1h"})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.HubURL, "/")+"/api/v1/registration-tokens", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.DevToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("creating a registration token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var tok struct {
		Token string `json:"token"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&tok); resp.StatusCode != http.StatusCreated || err != nil || tok.Token == "" {
		return "", fmt.Errorf("creating a registration token for site %s: HTTP %d (is the dev API token right?)", site, resp.StatusCode)
	}
	return tok.Token, nil
}

func (s *TunnelSink) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// labelSite sets a simulated site's labels in the hub (its place on the UI's
// map). Best effort: an older hub without the labels API, or a failure, only
// leaves the site unplaced.
func (s *TunnelSink) labelSite(ctx context.Context, hc *http.Client, fleet, site string, labels map[string]string) {
	body, err := json.Marshal(map[string]any{"labels": labels})
	if err != nil {
		return
	}
	u := strings.TrimRight(s.HubURL, "/") + "/api/v1/sites/" + url.PathEscape(fleet) + "/" + url.PathEscape(site) + "/labels"
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.DevToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		s.log().DebugContext(ctx, "labelling simulated site", "site", site, "err", err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.log().DebugContext(ctx, "labelling simulated site", "site", site, "status", resp.StatusCode)
	}
}

// importInventory lists the simulated nodes that have no identity yet in
// the hub's inventory (dev API), by serial with their cluster, as an admin
// does for real hardware (ADR-0008): they then register into their
// cluster, so the hub compares a site's node and cluster agents as one
// target. Without it a lab hub approves nodes with no cluster.
func (s *TunnelSink) importInventory(ctx context.Context, hc *http.Client, agents []*Agent) error {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"serial", "mac", "fleet", "site", "cluster", "node", "site_group"})
	n := 0
	for _, a := range agents {
		id := a.Identity()
		if a.Mode() != agentv1.AgentMode_AGENT_MODE_NODE || id.GetCluster() == "" {
			continue
		}
		if st, err := s.store(a).Load(ctx); err == nil && len(st.Chain) > 0 {
			continue // registered on an earlier run
		}
		_ = w.Write([]string{simFacts(a)().Serial, "", id.GetFleet(), id.GetSite(), id.GetCluster(), id.GetNode(), ""})
		n++
	}
	w.Flush()
	if n == 0 {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.HubURL, "/")+"/api/v1/inventory", &b)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.DevToken)
	req.Header.Set("Content-Type", "text/csv")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("importing the simulated nodes' inventory: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("importing the simulated nodes' inventory: HTTP %d", resp.StatusCode)
	}
	return nil
}

// limitedHub bounds concurrent machine-API calls, so thousands of simulated
// agents starting together don't flood the hub.
type limitedHub struct {
	identity.Hub
	slots chan struct{}
}

func (h *limitedHub) acquire(ctx context.Context) error {
	select {
	case h.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *limitedHub) release() { <-h.slots }

func (h *limitedHub) Register(ctx context.Context, token string, mode agentv1.AgentMode, key crypto.Signer, facts identity.Facts) (identity.Status, error) {
	if err := h.acquire(ctx); err != nil {
		return identity.Status{}, err
	}
	defer h.release()
	return h.Hub.Register(ctx, token, mode, key, facts)
}

func (h *limitedHub) Status(ctx context.Context, key crypto.Signer) (identity.Status, error) {
	if err := h.acquire(ctx); err != nil {
		return identity.Status{}, err
	}
	defer h.release()
	return h.Hub.Status(ctx, key)
}

func (h *limitedHub) Certificate(ctx context.Context, key crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error) {
	if err := h.acquire(ctx); err != nil {
		return nil, err
	}
	defer h.release()
	return h.Hub.Certificate(ctx, key, id)
}

func (h *limitedHub) Renew(ctx context.Context, current, next crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error) {
	if err := h.acquire(ctx); err != nil {
		return nil, err
	}
	defer h.release()
	return h.Hub.Renew(ctx, current, next, id)
}

// memStore keeps a simulated agent's identity in memory.
type memStore struct {
	mu sync.Mutex
	st *identity.State
}

func (m *memStore) Load(context.Context) (identity.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st == nil {
		return identity.State{}, identity.ErrNoState
	}
	return *m.st, nil
}

func (m *memStore) Save(_ context.Context, st identity.State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st = &st
	return nil
}

func (m *memStore) Clear(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st = nil
	return nil
}

func (s *TunnelSink) chunkSize() int {
	if s.ChunkSize <= 0 {
		return 100
	}
	return s.ChunkSize
}

// agentState presents a simulated agent's state to its tunnel client.
type agentState struct {
	a         *Agent
	chunkSize int
}

func (st agentState) Version() (uint64, []byte) { return st.a.Version() }

func (st agentState) Snapshot() (uint64, []byte, [][]*agentv1.Resource) {
	return st.a.SnapshotChunks(st.chunkSize)
}
