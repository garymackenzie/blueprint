package identity

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

var t0 = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// fakeHub mimics the hub: it approves after `pendingPolls` status polls,
// issues from a real CA and enforces renewal with the current key.
type fakeHub struct {
	mu           sync.Mutex
	ca           *pki.CA
	id           *agentv1.Identity
	pendingPolls int
	registered   map[string]bool // key fingerprint
	issued       bool
	currentKey   string
	registers    int
	failRenew    error
	dropReplies  int // renewals the hub records but whose reply is lost
	now          func() time.Time
}

func newFakeHub(t *testing.T, now func() time.Time) *fakeHub {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("inter", pki.IntermediateValidity, t0)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeHub{ca: ca, id: &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "pi-1"}, registered: map[string]bool{}, now: now}
}

func fp(t *testing.T, k crypto.Signer) string {
	t.Helper()
	f, err := pki.Fingerprint(k.Public())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (h *fakeHub) status(key crypto.Signer) Status {
	f, _ := pki.Fingerprint(key.Public())
	if !h.registered[f] {
		return Status{}
	}
	if h.pendingPolls > 0 {
		h.pendingPolls--
		return Status{Status: "pending"}
	}
	st := Status{Status: "approved"}
	if h.issued {
		st.Status = "issued"
	}
	st.Identity = &struct {
		Fleet   string `json:"fleet"`
		Site    string `json:"site"`
		Cluster string `json:"cluster"`
		Node    string `json:"node"`
	}{Fleet: h.id.Fleet, Site: h.id.Site, Node: h.id.Node}
	return st
}

func (h *fakeHub) Register(_ context.Context, token string, _ agentv1.AgentMode, key crypto.Signer, _ Facts) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if token != "bpr_good" {
		return Status{}, ErrTokenRejected
	}
	h.registers++
	f, _ := pki.Fingerprint(key.Public())
	h.registered[f] = true
	return Status{Status: "pending"}, nil
}

func (h *fakeHub) Status(_ context.Context, key crypto.Signer) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.status(key)
	if st.Status == "" {
		return st, ErrNotRegistered
	}
	return st, nil
}

func (h *fakeHub) issue(key crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error) {
	der, err := pki.NewCSR(key, id)
	if err != nil {
		return nil, err
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		return nil, err
	}
	leaf, err := h.ca.IssueAgent(csr, pki.AgentValidity, h.now())
	if err != nil {
		return nil, err
	}
	return h.ca.ChainFor(leaf), nil
}

func (h *fakeHub) Certificate(_ context.Context, key crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.issued {
		return nil, ErrConflict
	}
	h.issued = true
	h.currentKey, _ = pki.Fingerprint(key.Public())
	return h.issue(key, id)
}

func (h *fakeHub) Renew(_ context.Context, current, next crypto.Signer, id *agentv1.Identity) ([]*x509.Certificate, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failRenew != nil {
		return nil, h.failRenew
	}
	if f, _ := pki.Fingerprint(current.Public()); f != h.currentKey {
		return nil, ErrStartOver
	}
	h.currentKey, _ = pki.Fingerprint(next.Public())
	if h.dropReplies > 0 {
		h.dropReplies--
		return nil, ErrHub // recorded, but the agent never hears back
	}
	return h.issue(next, id)
}

// testManager uses a fake clock: Sleep advances it, and stops the manager
// once `stopAfter` sleeps have happened.
type clock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps int
	stop   int
	cancel context.CancelFunc
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps++
	done := c.stop > 0 && c.sleeps >= c.stop
	c.mu.Unlock()
	if done {
		c.cancel()
	}
	return ctx.Err()
}

func TestManagerRegistersWaitsAndRenews(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clk := &clock{now: t0, cancel: cancel, stop: 6}
	hub := newFakeHub(t, clk.Now)
	hub.pendingPolls = 2
	store := FileStore{Dir: filepath.Join(t.TempDir(), "identity")}
	var got []State
	m := &Manager{
		Store: store, Hub: hub, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: "bpr_good",
		Now: clk.Now, Sleep: clk.Sleep, OnIdentity: func(s State) { got = append(got, s) },
	}
	if err := m.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if len(got) < 2 {
		t.Fatalf("expected the first certificate and at least one renewal, got %d", len(got))
	}
	id, mode, ok := got[0].Identity()
	if !ok || id.GetNode() != "pi-1" || mode != agentv1.AgentMode_AGENT_MODE_NODE {
		t.Fatalf("identity: %v %v %v", id, mode, ok)
	}
	if fp(t, got[0].Key) == fp(t, got[1].Key) {
		t.Fatal("renewal must rotate the key")
	}
	if hub.registers != 1 {
		t.Fatalf("registered %d times, want once", hub.registers)
	}
	// The newest key and certificate are on disk, and the token isn't.
	saved, err := store.Load(ctx)
	if err != nil || fp(t, saved.Key) != fp(t, got[len(got)-1].Key) {
		t.Fatalf("stored state: %v", err)
	}
	entries, _ := os.ReadDir(store.Dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(store.Dir, e.Name()))
		if strings.Contains(string(b), "bpr_good") {
			t.Fatalf("token written to %s", e.Name())
		}
	}
	if fi, err := os.Stat(filepath.Join(store.Dir, keyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode: %v %v", fi, err)
	}
}

func TestManagerResumesAndRecoversAfterCrash(t *testing.T) {
	t.Parallel()
	clk := &clock{now: t0}
	hub := newFakeHub(t, clk.Now)
	store := FileStore{Dir: t.TempDir()}

	// A key saved and registered, then the certificate issued, but the agent
	// died before saving it.
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Save(context.Background(), State{Key: key}); err != nil {
		t.Fatal(err)
	}
	hub.registered[fp(t, key)] = true
	if _, err = hub.Certificate(context.Background(), key, hub.id); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clk.cancel = cancel
	var first State
	m := &Manager{
		Store: store, Hub: hub, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: "bpr_good", Now: clk.Now, Sleep: clk.Sleep,
		OnIdentity: func(s State) {
			if first.Key == nil {
				first = s
				cancel()
			}
		},
	}
	if err = m.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if first.Key == nil || fp(t, first.Key) == fp(t, key) {
		t.Fatal("expected recovery by renewing with the saved key")
	}
	if hub.registers != 1 {
		t.Fatalf("re-sent registration %d times; want one idempotent resend", hub.registers)
	}
}

func TestManagerStartsOverWhenRevoked(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Sleeps: first pending poll, renewal wait, second pending poll, then stop.
	clk := &clock{now: t0, cancel: cancel, stop: 4}
	hub := newFakeHub(t, clk.Now)
	store := FileStore{Dir: t.TempDir()}
	issued := 0
	m := &Manager{
		Store: store, Hub: hub, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: "bpr_good", Now: clk.Now, Sleep: clk.Sleep,
		OnIdentity: func(State) {
			issued++
			if issued == 1 {
				hub.mu.Lock()
				hub.failRenew = ErrStartOver // the admin revoked it
				hub.issued = false
				hub.mu.Unlock()
			} else {
				hub.mu.Lock()
				hub.failRenew = nil
				hub.mu.Unlock()
			}
		},
	}
	if err := m.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if issued < 2 || hub.registers != 2 {
		t.Fatalf("expected a fresh registration after revocation: issued=%d registers=%d", issued, hub.registers)
	}
}

func TestManagerNeedsToken(t *testing.T) {
	t.Parallel()
	m := &Manager{Store: FileStore{Dir: t.TempDir()}, Hub: newFakeHub(t, time.Now)}
	if err := m.Run(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Fatalf("err = %v", err)
	}
}

func TestFileStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := FileStore{Dir: filepath.Join(t.TempDir(), "id")}
	if _, err := s.Load(ctx); !errors.Is(err, ErrNoState) {
		t.Fatalf("empty: %v", err)
	}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, State{Key: key}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx)
	if err != nil || len(got.Chain) != 0 || fp(t, got.Key) != fp(t, key) {
		t.Fatalf("pending state: %v", err)
	}
	if _, _, ok := got.Identity(); ok {
		t.Fatal("pending state has no identity")
	}
	// Unchanged saves don't rewrite the file (SD-card wear).
	before, _ := os.Stat(filepath.Join(s.Dir, keyFile))
	time.Sleep(10 * time.Millisecond)
	if err = s.Save(ctx, State{Key: key}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(filepath.Join(s.Dir, keyFile))
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("unchanged key was rewritten")
	}
	if err = os.WriteFile(filepath.Join(s.Dir, certFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("garbage certificate accepted")
	}
	if err = s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrNoState) {
		t.Fatalf("after clear: %v", err)
	}
	if err = os.WriteFile(filepath.Join(s.Dir, keyFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("garbage key accepted")
	}
}

func TestCollectFacts(t *testing.T) {
	t.Parallel()
	mac := func(s string) net.HardwareAddr { m, _ := net.ParseMAC(s); return m }
	src := FactSources{
		Root: fstest.MapFS{
			"sys/class/dmi/id/product_serial": {Data: []byte("To Be Filled By O.E.M.\n")}, // placeholder: skipped
			"proc/device-tree/serial-number":  {Data: []byte("10000000abcdef01\x00")},
			"proc/device-tree/model":          {Data: []byte("Raspberry Pi 5 Model B Rev 1.0\x00")},
		},
		Hostname: func() (string, error) { return "pi-1", nil },
		Interfaces: func() ([]Interface, error) {
			return []Interface{
				{Name: "lo", MAC: nil, Flags: net.FlagLoopback},
				{Name: "eth0", MAC: mac("dc:a6:32:01:02:03")},
				{Name: "wlan0", MAC: mac("dc:a6:32:01:02:04")},
				{Name: "docker0", MAC: mac("02:42:ac:11:00:02")},
				{Name: "veth1234", MAC: mac("de:ad:be:ef:00:01")},
				{Name: "eth1", MAC: mac("06:00:00:00:00:01")}, // locally administered
			}, nil
		},
	}
	f := CollectFacts(src)
	if f.Serial != "10000000abcdef01" || f.Model != "Raspberry Pi 5 Model B Rev 1.0" || f.Hostname != "pi-1" {
		t.Fatalf("facts: %+v", f)
	}
	if strings.Join(f.MACs, ",") != "dc:a6:32:01:02:03,dc:a6:32:01:02:04" {
		t.Fatalf("MACs: %v", f.MACs)
	}
	empty := CollectFacts(FactSources{Root: fstest.MapFS{}})
	if empty.Serial != "" || len(empty.MACs) != 0 {
		t.Fatalf("empty: %+v", empty)
	}
	if _, err := SystemInterfaces(); err != nil {
		t.Fatalf("system interfaces: %v", err)
	}
}

func TestClientStatusMapping(t *testing.T) {
	t.Parallel()
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	for code, want := range map[int]error{
		http.StatusUnauthorized: ErrTokenRejected, http.StatusNotFound: ErrNotRegistered,
		http.StatusForbidden: ErrRejected, http.StatusConflict: ErrConflict, http.StatusBadGateway: ErrHub,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":"x"}`))
		}))
		c, clientErr := NewClient(srv.URL, nil, false)
		if clientErr != nil {
			t.Fatal(clientErr)
		}
		if _, err = c.Status(context.Background(), key); !errors.Is(err, want) {
			t.Errorf("%d: err = %v, want %v", code, err, want)
		}
		if code == http.StatusForbidden {
			if _, err = c.Renew(context.Background(), key, key, &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}); !errors.Is(err, ErrStartOver) {
				t.Errorf("renew 403: %v", err)
			}
		}
		srv.Close()
	}
	if _, err = NewClient("https://hub", []byte("not a cert"), false); err == nil {
		t.Fatal("bad CA bundle accepted")
	}
	c, err := NewClient("http://127.0.0.1:1", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(context.Background(), "t", agentv1.AgentMode_AGENT_MODE_NODE, key, Facts{}); !errors.Is(err, ErrHub) {
		t.Fatalf("unreachable: %v", err)
	}
}

// statusHub overrides Status replies to exercise the waiting paths.
type statusHub struct {
	*fakeHub
	replies []func() (Status, error)
}

func (s *statusHub) Status(ctx context.Context, key crypto.Signer) (Status, error) {
	if len(s.replies) > 0 {
		r := s.replies[0]
		s.replies = s.replies[1:]
		return r()
	}
	return s.fakeHub.Status(ctx, key)
}

func TestManagerWaitingPaths(t *testing.T) {
	t.Parallel()
	t.Run("rejected token keeps retrying", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clk := &clock{now: t0, cancel: cancel, stop: 3}
		hub := newFakeHub(t, clk.Now)
		m := &Manager{Store: FileStore{Dir: t.TempDir()}, Hub: hub, Token: "bpr_bad", Now: clk.Now, Sleep: clk.Sleep}
		if err := m.Run(ctx); !errors.Is(err, context.Canceled) || clk.sleeps != 3 {
			t.Fatalf("err=%v sleeps=%d", err, clk.sleeps)
		}
	})
	t.Run("lost registration, admin rejection, then approval", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clk := &clock{now: t0, cancel: cancel}
		hub := &statusHub{fakeHub: newFakeHub(t, clk.Now)}
		hub.replies = []func() (Status, error){
			func() (Status, error) { return Status{}, ErrNotRegistered }, // hub lost it: register again
			func() (Status, error) { return Status{Status: "rejected", Message: "no"}, nil },
			func() (Status, error) { return Status{}, ErrHub },                // network blip
			func() (Status, error) { return Status{Status: "approved"}, nil }, // approved without identity: error, retry
		}
		got := 0
		m := &Manager{
			Store: FileStore{Dir: t.TempDir()}, Hub: hub, Token: "bpr_good", Now: clk.Now, Sleep: clk.Sleep,
			OnIdentity: func(State) { got++; cancel() },
		}
		if err := m.Run(ctx); !errors.Is(err, context.Canceled) || got != 1 || hub.registers != 2 {
			t.Fatalf("err=%v got=%d registers=%d", err, got, hub.registers)
		}
	})
	t.Run("renewal failure is retried", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clk := &clock{now: t0, cancel: cancel}
		hub := newFakeHub(t, clk.Now)
		hub.failRenew = ErrHub
		got := 0
		m := &Manager{Store: FileStore{Dir: t.TempDir()}, Hub: hub, Token: "bpr_good", Now: clk.Now, Sleep: func(ctx context.Context, d time.Duration) error {
			if clk.sleeps == 3 { // after two failed renewals the hub recovers
				hub.mu.Lock()
				hub.failRenew = nil
				hub.mu.Unlock()
			}
			return clk.Sleep(ctx, d)
		}, OnIdentity: func(State) {
			got++
			if got == 2 {
				cancel()
			}
		}}
		if err := m.Run(ctx); !errors.Is(err, context.Canceled) || got != 2 {
			t.Fatalf("err=%v got=%d", err, got)
		}
	})
}

// The hub records a renewal but the reply is lost: the agent must not lose its
// identity (it saved the next key before asking, and proves it on retry).
func TestManagerSurvivesLostRenewalReply(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clk := &clock{now: t0, cancel: cancel}
	hub := newFakeHub(t, clk.Now)
	store := FileStore{Dir: t.TempDir()}
	got := 0
	m := &Manager{
		Store: store, Hub: hub, Token: "bpr_good", Now: clk.Now, Sleep: clk.Sleep,
		OnIdentity: func(State) {
			got++
			if got == 1 {
				hub.mu.Lock()
				hub.dropReplies = 1
				hub.mu.Unlock()
			}
			if got == 2 {
				cancel()
			}
		},
	}
	if err := m.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if got != 2 || hub.registers != 1 {
		t.Fatalf("identity lost after a dropped reply: got=%d registers=%d", got, hub.registers)
	}
	st, err := store.Load(ctx)
	if err != nil || st.Next != nil || fp(t, st.Key) != hub.currentKey {
		t.Fatalf("stored state after recovery: %v", err)
	}
}

func TestClientRefusesPlainHTTP(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"https://hub.example.com", "http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080"} {
		if _, err := NewClient(ok, nil, false); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://hub.example.com", "http://10.0.0.5:8080"} {
		if _, err := NewClient(bad, nil, false); !errors.Is(err, ErrInsecureHub) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if _, err := NewClient("not a url", nil, false); err == nil {
		t.Error("garbage URL accepted")
	}
	// The lab switch allows plain http to another machine, nothing else.
	if _, err := NewClient("http://192.168.1.10:8080", nil, true); err != nil {
		t.Errorf("lab switch: %v", err)
	}
	if _, err := NewClient("ftp://192.168.1.10", nil, true); !errors.Is(err, ErrInsecureHub) {
		t.Errorf("lab switch allowed ftp: %v", err)
	}
	// Redirects are not followed (one to http would resend the token).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Register(context.Background(), "bpr_x", agentv1.AgentMode_AGENT_MODE_NODE, key, Facts{}); !errors.Is(err, ErrHub) {
		t.Fatalf("redirect: %v", err)
	}
}

func TestCheckChainPathAndPinnedRoot(t *testing.T) {
	t.Parallel()
	now := time.Now()
	newCA := func(name string) (*pki.CA, *pki.CA) {
		root, err := pki.NewRootCA(name+" root", pki.RootValidity, now)
		if err != nil {
			t.Fatal(err)
		}
		inter, err := root.NewIntermediate(name+" inter", pki.IntermediateValidity, now)
		if err != nil {
			t.Fatal(err)
		}
		return root, inter
	}
	realRootCA, real := newCA("real")
	evilRootCA, evil := newCA("evil")
	id := &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "pi-1"}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := real.IssueAgent(csr, pki.AgentValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	// The hub sends leaf, its CA and the root; the root is the pinned anchor.
	good := append(real.ChainFor(leaf), realRootCA.Cert)
	realRoot, evilRoot := realRootCA.Cert, evilRootCA.Cert

	if err = checkChain(good, key, id, nil, now); err != nil {
		t.Fatalf("good chain on first use: %v", err)
	}
	if err = checkChain(good, key, id, realRoot, now); err != nil {
		t.Fatalf("good chain with the pinned root: %v", err)
	}
	tests := map[string]struct {
		chain  []*x509.Certificate
		pinned *x509.Certificate
	}{
		"attacker root appended":       {append(append([]*x509.Certificate{}, good...), evilRoot), nil},
		"leaf only":                    {good[:1], nil},
		"intermediate from another CA": {[]*x509.Certificate{leaf, evil.Cert, evilRoot}, nil},
		"different root than pinned":   {good, evil.Cert},
	}
	for name, tt := range tests {
		if err = checkChain(tt.chain, key, id, tt.pinned, now); !errors.Is(err, ErrHub) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	if err = checkChain(good, key, id, nil, now.Add(2*pki.AgentValidity)); !errors.Is(err, ErrHub) {
		t.Errorf("expired leaf accepted: %v", err)
	}
	if err = checkChain(good, key, id, evilRoot, now); !errors.Is(err, ErrRootChanged) {
		t.Errorf("changed root: %v, want ErrRootChanged", err)
	}

	// The hub rotates its intermediate under the same root: still accepted.
	rotated, err := realRootCA.NewIntermediate("real inter 2", pki.IntermediateValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	leaf2, err := rotated.IssueAgent(csr, pki.AgentValidity, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = checkChain(append(rotated.ChainFor(leaf2), realRootCA.Cert), key, id, realRoot, now); err != nil {
		t.Errorf("rotated intermediate refused: %v", err)
	}
	// An agent that pinned the intermediate (chain saved without the root)
	// accepts the first chain that adds the root above it.
	if err = checkChain(good, key, id, real.Cert, now); err != nil {
		t.Errorf("chain adding the root refused for an intermediate pin: %v", err)
	}
}
