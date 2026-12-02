package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// fakeHub accepts relay tunnels and echoes every stream back, standing in
// for the gateway (agent code may not import hub code).
type fakeHub struct {
	t     *testing.T
	ca    *pki.CA
	root  *x509.Certificate
	srv   *httptest.Server
	roots *x509.CertPool

	mu       sync.Mutex
	sessions int
	serials  []string
	live     *websocket.Conn
	refuse   bool // answer 503 to relay tunnels
	trust    agentv1.RelayTrust
	vouches  []*relayv1.Vouch
	revoke   bool // close vouched streams as revoked at Hello
	// registration: the hub accepts registration streams (ADR-0022).
	registration bool
	opens        []*relayv1.Open
}

func (h *fakeHub) openList() []*relayv1.Open {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*relayv1.Open(nil), h.opens...)
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("inter", pki.IntermediateValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHub{t: t, ca: ca, root: root.Cert}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueServer([]string{"127.0.0.1"}, key.Public(), time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var chain [][]byte
	for _, c := range ca.ChainFor(leaf) {
		chain = append(chain, c.Raw)
	}
	h.srv = httptest.NewUnstartedServer(http.HandlerFunc(h.serve))
	h.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert,
		Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key, Leaf: leaf}},
	}
	h.srv.StartTLS()
	t.Cleanup(h.srv.Close)
	h.roots = x509.NewCertPool()
	h.roots.AddCert(root.Cert)
	return h
}

func (h *fakeHub) url() string {
	return strings.Replace(h.srv.URL, "https://", "wss://", 1) + "/v1/relay"
}

// creds issues an agent certificate for id.
func (h *fakeHub) creds(id *agentv1.Identity, mode agentv1.AgentMode) tunnel.Credentials {
	h.t.Helper()
	key, err := pki.NewKey()
	if err != nil {
		h.t.Fatal(err)
	}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		h.t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		h.t.Fatal(err)
	}
	leaf, err := h.ca.IssueAgent(csr, time.Hour, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	var raw [][]byte
	for _, c := range h.ca.ChainFor(leaf) {
		raw = append(raw, c.Raw)
	}
	return tunnel.Credentials{Certificate: tls.Certificate{Certificate: raw, PrivateKey: key, Leaf: leaf}, Identity: id, Mode: mode, HubRoots: h.roots}
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	refuse, registration := h.refuse, h.registration
	h.mu.Unlock()
	if refuse {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol.RelayID}})
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ctx := r.Context()
	var sendMu sync.Mutex
	send := func(ctx context.Context, f *relayv1.RelayFrame) error {
		data, mErr := proto.Marshal(f)
		if mErr != nil {
			return mErr
		}
		sendMu.Lock()
		defer sendMu.Unlock()
		return ws.Write(ctx, websocket.MessageBinary, data)
	}
	read := func() (*relayv1.RelayFrame, error) {
		_, data, rErr := ws.Read(context.WithoutCancel(ctx))
		if rErr != nil {
			return nil, rErr
		}
		f := &relayv1.RelayFrame{}
		return f, proto.Unmarshal(data, f)
	}
	f, err := read()
	if err != nil || f.GetHello() == nil {
		return
	}
	h.mu.Lock()
	h.sessions++
	h.serials = append(h.serials, r.TLS.PeerCertificates[0].SerialNumber.String())
	h.live = ws
	h.mu.Unlock()
	if send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_HelloAck{HelloAck: &relayv1.RelayHelloAck{
		ProtocolVersion: protocol.RelayID, SessionId: "s", InitialWindow: 8 << 10, MaxStreams: 16,
		HeartbeatInterval: durationpb.New(time.Second), Trust: h.trustGranted(), Registration: registration,
	}}}) != nil {
		return
	}
	mux := relaymux.New(context.WithoutCancel(ctx), relaymux.Config{Send: send, Window: 8 << 10, MaxStreams: 16})
	defer mux.Close(nil)
	go func() { // echo every stream
		for {
			s, err := mux.Accept(context.WithoutCancel(ctx))
			if err != nil {
				return
			}
			h.mu.Lock()
			h.opens = append(h.opens, s.OpenFrame())
			h.mu.Unlock()
			if s.OpenFrame().GetVouch() != nil {
				go h.vouched(s)
				continue
			}
			go func() { _, _ = io.Copy(s, s); _ = s.Close() }()
		}
	}()
	for {
		f, err := read()
		if err != nil {
			return
		}
		if mux.Deliver(f) != nil { //nolint:contextcheck // the mux uses its own context
			return
		}
	}
}

func (h *fakeHub) sessionCount() int { h.mu.Lock(); defer h.mu.Unlock(); return h.sessions }

// drop closes the live relay tunnel abruptly.
func (h *fakeHub) drop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live != nil {
		_ = h.live.CloseNow()
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *fakeHub) trustGranted() agentv1.RelayTrust {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.trust == agentv1.RelayTrust_RELAY_TRUST_UNSPECIFIED {
		return agentv1.RelayTrust_RELAY_TRUST_BLIND
	}
	return h.trust
}

// vouched plays the hub for a vouched stream: HelloAck to Hello (or a
// revocation), then every frame echoed back.
func (h *fakeHub) vouched(s *relaymux.Stream) {
	h.mu.Lock()
	h.vouches = append(h.vouches, s.OpenFrame().GetVouch())
	revoke := h.revoke
	h.mu.Unlock()
	for {
		msg, err := relaymux.ReadFrame(s, 4<<20)
		if err != nil {
			return
		}
		f := &agentv1.Frame{}
		if proto.Unmarshal(msg, f) != nil {
			return
		}
		if f.GetHello() == nil {
			_ = relaymux.WriteFrame(s, msg)
			continue
		}
		if revoke {
			_ = s.CloseWith(relayv1.Close_CODE_REVOKED, "agent revoked")
			return
		}
		ack, _ := proto.Marshal(&agentv1.Frame{Seq: 1, Origin: f.GetOrigin(), Body: &agentv1.Frame_HelloAck{HelloAck: &agentv1.HelloAck{
			ProtocolVersion: protocol.ID, SessionId: "v1", HeartbeatInterval: durationpb.New(time.Second),
		}}})
		_ = relaymux.WriteFrame(s, ack)
	}
}

func (h *fakeHub) vouchList() []*relayv1.Vouch {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*relayv1.Vouch(nil), h.vouches...)
}
