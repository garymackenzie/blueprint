package identity

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// Errors from the hub, mapped from its HTTP status codes.
var (
	// ErrTokenRejected: the registration token was not accepted (401).
	ErrTokenRejected = errors.New("registration token not accepted")
	// ErrNotRegistered: the hub has no registration for this key (404).
	ErrNotRegistered = errors.New("hub has no registration for this key")
	// ErrRejected: an administrator rejected the registration (403).
	ErrRejected = errors.New("registration was rejected")
	// ErrConflict: e.g. not approved yet or certificate already issued (409).
	ErrConflict = errors.New("hub refused the request in the current state")
	// ErrStartOver: the hub retired or revoked this agent, or no longer
	// accepts its key (403 on renewal): register again with a new key.
	ErrStartOver = errors.New("hub no longer accepts this agent's key")
	// ErrHub is any other failure: retry later.
	ErrHub = errors.New("hub request failed")
	// ErrRootChanged: the hub's certificates no longer chain to the root
	// this agent first registered with. Either the hub's CA was replaced
	// (re-register the agent: clear its identity and give it a token) or
	// someone is impersonating the hub.
	ErrRootChanged = fmt.Errorf("%w: certificate chain no longer leads to the root this agent registered with; re-register the agent if the hub's CA was replaced", ErrHub)
	// ErrMisdirected: the site relay that carried the request may not carry
	// it (421: a token for another fleet or site, or an identity at another
	// site, ADR-0022). Retry another way; never a reason to start over.
	ErrMisdirected = fmt.Errorf("%w: the site relay can't carry this request", ErrHub)
	// ErrInsecureHub: the hub URL isn't https (and not localhost).
	ErrInsecureHub = errors.New("hub URL must use https (plain http is allowed only for localhost, or in a lab with BP_ALLOW_INSECURE_HUB=true)")
)

// Client talks to the hub's machine-facing registration API.
type Client struct {
	// Base is the hub address, e.g. https://hub.example.com.
	Base string
	HTTP *http.Client

	route RouteDialer // set by UseRoute
}

// RouteDialer picks how registration requests reach the hub: through the
// site relay or directly (relay.Path, ADR-0022). The client runs its own
// HTTPS over the connection, so a relay carries it blind.
type RouteDialer interface {
	DialRegistration(ctx context.Context, network, addr string) (net.Conn, error)
	// RegistrationUnreachable reports that a request on the last route failed
	// below HTTP or was misdirected (421): the next dial tries another way.
	RegistrationUnreachable()
}

// UseRoute makes the client dial through r, and reports whether it does.
// Only for an https hub without an HTTP proxy: a relay must never carry
// the token in clear text, and a proxy's CONNECT can't go through one.
func (c *Client) UseRoute(r RouteDialer) bool {
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok || !strings.HasPrefix(c.Base, "https://") {
		return false
	}
	if tr.Proxy != nil {
		req, err := http.NewRequest(http.MethodPost, c.Base, http.NoBody) //nolint:noctx // only asks the proxy setting
		if err != nil {
			return false
		}
		if proxy, perr := tr.Proxy(req); perr != nil || proxy != nil {
			return false
		}
	}
	tr.DialContext = r.DialRegistration
	c.route = r
	return true
}

// unreachable tells the route a request failed on it and drops the idle
// connection, so the next request dials again.
func (c *Client) unreachable() {
	if c.route == nil {
		return
	}
	c.route.RegistrationUnreachable()
	if tr, ok := c.HTTP.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

// NewClient builds a client. caPEM, if not empty, is the only root trusted
// for the hub's certificate (ADR-0008 "blueprint" mode); otherwise the system
// roots are used ("letsencrypt" and "provided" modes). allowInsecure permits
// plain http to any host: labs only, since the registration token then
// travels unencrypted.
func NewClient(base string, caPEM []byte, allowInsecure bool) (*Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("%w: hub CA bundle has no certificates", ErrHub)
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	tr.MaxIdleConns, tr.IdleConnTimeout = 1, 30*time.Second
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: hub URL %q", ErrHub, base)
	}
	// The token and certificates must never travel in clear text: plain HTTP
	// only to a hub on this machine (tests, local labs).
	labHTTP := allowInsecure && u.Scheme == "http"
	if u.Scheme != "https" && !isLoopback(u.Hostname()) && !labHTTP {
		return nil, fmt.Errorf("%w: got %q", ErrInsecureHub, base)
	}
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{
		Timeout: 30 * time.Second, Transport: tr,
		// Never follow redirects: one to http would resend the token in clear text.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Status is the hub's view of a registration.
type Status struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Identity *struct {
		Fleet   string `json:"fleet"`
		Site    string `json:"site"`
		Cluster string `json:"cluster"`
		Node    string `json:"node"`
	} `json:"identity"`
}

// AssignedIdentity returns the identity once the hub has assigned one.
func (s Status) AssignedIdentity() *agentv1.Identity {
	if s.Identity == nil {
		return nil
	}
	return &agentv1.Identity{Fleet: s.Identity.Fleet, Site: s.Identity.Site, Cluster: s.Identity.Cluster, Node: s.Identity.Node}
}

func modeName(m agentv1.AgentMode) string {
	if m == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return "cluster"
	}
	return "node"
}

// Register sends the token, a registration CSR for key and the facts.
func (c *Client) Register(ctx context.Context, token string, mode agentv1.AgentMode, key cryptoSigner, facts Facts) (Status, error) {
	csr, err := pki.NewRegistrationCSR(key)
	if err != nil {
		return Status{}, err
	}
	var st Status
	err = c.post(ctx, "/v1/register", map[string]any{"token": token, "mode": modeName(mode), "csr": csr, "facts": facts}, &st)
	return st, err
}

// Status polls the registration of key.
func (c *Client) Status(ctx context.Context, key cryptoSigner) (Status, error) {
	csr, err := pki.NewRegistrationCSR(key)
	if err != nil {
		return Status{}, err
	}
	var st Status
	err = c.post(ctx, "/v1/register/status", map[string]any{"csr": csr}, &st)
	return st, err
}

// Certificate collects the first certificate for an approved registration.
func (c *Client) Certificate(ctx context.Context, key cryptoSigner, id *agentv1.Identity) ([]*x509.Certificate, error) {
	csr, err := pki.NewCSR(key, id)
	if err != nil {
		return nil, err
	}
	return c.chain(ctx, "/v1/register/certificate", map[string]any{"csr": csr})
}

// Renew asks for a certificate for next, signed by current (ADR-0008).
func (c *Client) Renew(ctx context.Context, current, next cryptoSigner, id *agentv1.Identity) ([]*x509.Certificate, error) {
	csr, err := pki.NewCSR(next, id)
	if err != nil {
		return nil, err
	}
	sig, err := pki.SignRenewal(current, csr)
	if err != nil {
		return nil, err
	}
	chain, err := c.chain(ctx, "/v1/renew", map[string]any{"csr": csr, "signature": sig})
	if errors.Is(err, ErrRejected) {
		return nil, fmt.Errorf("%w: %w", ErrStartOver, err)
	}
	return chain, err
}

func (c *Client) chain(ctx context.Context, path string, body any) ([]*x509.Certificate, error) {
	var resp struct {
		ChainPEM string `json:"chain_pem"`
	}
	if err := c.post(ctx, path, body, &resp); err != nil {
		return nil, err
	}
	chain, err := pki.ParseCertsPEM([]byte(resp.ChainPEM))
	if err != nil {
		return nil, fmt.Errorf("%w: bad certificate chain: %w", ErrHub, err)
	}
	return chain, nil
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encoding request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHub, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.unreachable()
		return fmt.Errorf("%w: %w", ErrHub, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: reading response: %w", ErrHub, err)
	}
	if resp.StatusCode == http.StatusOK {
		if err = json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%w: decoding response: %w", ErrHub, err)
		}
		return nil
	}
	var e struct{ Error string }
	_ = json.Unmarshal(raw, &e) // best effort: the status code decides
	sentinel := ErrHub
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		sentinel = ErrTokenRejected
	case http.StatusNotFound:
		sentinel = ErrNotRegistered
	case http.StatusForbidden:
		sentinel = ErrRejected
	case http.StatusConflict:
		sentinel = ErrConflict
	case http.StatusMisdirectedRequest:
		sentinel = ErrMisdirected
		c.unreachable()
	}
	return fmt.Errorf("%w: %s %d %s", sentinel, path, resp.StatusCode, e.Error)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
