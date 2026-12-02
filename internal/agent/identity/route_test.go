package identity

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// tapRoute stands in for the site relay: it dials the hub and records every
// byte the agent sends, as a relay would see them.
type tapRoute struct {
	hub         string
	fail        bool
	mu          sync.Mutex
	seen        bytes.Buffer
	unreachable atomic.Int32
}

func (r *tapRoute) DialRegistration(ctx context.Context, network, _ string) (net.Conn, error) {
	if r.fail {
		return nil, errors.New("relay gone")
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, network, r.hub)
	if err != nil {
		return nil, err
	}
	return &tapConn{Conn: c, r: r}, nil
}

func (r *tapRoute) RegistrationUnreachable() { r.unreachable.Add(1) }

type tapConn struct {
	net.Conn
	r *tapRoute
}

func (c *tapConn) Write(p []byte) (int, error) {
	c.r.mu.Lock()
	c.r.seen.Write(p)
	c.r.mu.Unlock()
	return c.Conn.Write(p)
}

func tlsHub(t *testing.T, code int, body string) (*httptest.Server, []byte) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// Through the relay the token travels inside the agent's own TLS: the relay
// sees none of it (ADR-0022).
func TestClientRouteIsBlind(t *testing.T) {
	t.Parallel()
	srv, caPEM := tlsHub(t, http.StatusOK, `{"status":"pending","message":"awaiting approval"}`)
	c, err := NewClient(srv.URL, caPEM, false)
	if err != nil {
		t.Fatal(err)
	}
	route := &tapRoute{hub: srv.Listener.Addr().String()}
	if !c.UseRoute(route) {
		t.Fatal("route refused for an https hub")
	}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	const token = "bpr_0123456789abcdef.TOPSECRETTOKENVALUE"
	st, err := c.Register(context.Background(), token, agentv1.AgentMode_AGENT_MODE_NODE, key, Facts{Serial: "SERIAL-123"})
	if err != nil || st.Status != "pending" {
		t.Fatalf("register through the route: %+v %v", st, err)
	}
	route.mu.Lock()
	seen := route.seen.Bytes()
	route.mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("nothing went through the route")
	}
	for _, secret := range []string{"TOPSECRETTOKENVALUE", "SERIAL-123", "/v1/register"} {
		if bytes.Contains(seen, []byte(secret)) {
			t.Fatalf("the relay could read %q", secret)
		}
	}
}

func TestClientRouteFailures(t *testing.T) {
	t.Parallel()
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	id := &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}

	// 421: misdirected through this relay. Try another way; never start over.
	srv, caPEM := tlsHub(t, http.StatusMisdirectedRequest, `{"error":"request is not for this relay's fleet and site"}`)
	c, err := NewClient(srv.URL, caPEM, false)
	if err != nil {
		t.Fatal(err)
	}
	route := &tapRoute{hub: srv.Listener.Addr().String()}
	c.UseRoute(route)
	if _, err = c.Renew(context.Background(), key, key, id); !errors.Is(err, ErrMisdirected) || !errors.Is(err, ErrHub) || errors.Is(err, ErrStartOver) {
		t.Fatalf("renew 421: %v", err)
	}
	if route.unreachable.Load() != 1 {
		t.Fatal("421 didn't switch the route")
	}

	// No connection at all: also switch.
	route.fail = true
	if _, err = c.Status(context.Background(), key); !errors.Is(err, ErrHub) {
		t.Fatalf("unreachable: %v", err)
	}
	if route.unreachable.Load() != 2 {
		t.Fatal("a failed dial didn't switch the route")
	}

	// Never through a relay over plain http: the token would be readable.
	plain, err := NewClient("http://127.0.0.1:1", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.UseRoute(&tapRoute{}) {
		t.Fatal("route accepted for a plain-http hub")
	}
}
