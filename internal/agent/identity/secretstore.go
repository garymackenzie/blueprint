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
	"os"
	"strings"
	"sync"
	"time"

	"github.com/garymackenzie/blueprint/internal/pki"
)

// Service-account files mounted into every pod.
const (
	saDir           = "/var/run/secrets/kubernetes.io/serviceaccount"
	secretKeyField  = "key.pem"
	secretCertField = "cert.pem"
	secretNextField = "key.next.pem" //nolint:gosec // a field name in the Secret, not a credential
)

// SecretStore keeps the cluster agent's key and certificate in one Secret in
// its own namespace (ADR-0008). Its Role allows get and patch on that Secret
// by name only, so the agent still can't read any other Secret (CLAUDE.md
// invariant 7). It talks to the API server directly (two calls) rather than
// pulling in client-go, to protect the agent's footprint.
type SecretStore struct {
	// API is the API server base URL, e.g. https://10.43.0.1:443.
	API       string
	Namespace string
	Name      string
	// Token returns the current service-account token (projected tokens
	// rotate, so it is read on every request).
	Token func() (string, error)
	HTTP  *http.Client

	mu   sync.Mutex
	last map[string][]byte // data as last read or written, to skip no-op writes
}

// InClusterSecretStore builds a SecretStore from the pod's service account.
func InClusterSecretStore(name string) (*SecretStore, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in Kubernetes (KUBERNETES_SERVICE_HOST unset)")
	}
	ns, err := os.ReadFile(saDir + "/namespace")
	if err != nil {
		return nil, fmt.Errorf("reading namespace: %w", err)
	}
	caPEM, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("reading cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("cluster CA bundle has no certificates")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, MaxIdleConns: 1, IdleConnTimeout: 30 * time.Second}
	return &SecretStore{
		API:       "https://" + net.JoinHostPort(host, port),
		Namespace: strings.TrimSpace(string(ns)),
		Name:      name,
		Token: func() (string, error) {
			b, readErr := os.ReadFile(saDir + "/token")
			return strings.TrimSpace(string(b)), readErr
		},
		HTTP: &http.Client{Timeout: 15 * time.Second, Transport: tr},
	}, nil
}

func (s *SecretStore) url() string {
	return s.API + "/api/v1/namespaces/" + url.PathEscape(s.Namespace) + "/secrets/" + url.PathEscape(s.Name)
}

func (s *SecretStore) do(ctx context.Context, method string, body []byte, out any) error {
	tok, err := s.Token()
	if err != nil {
		return fmt.Errorf("reading service-account token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.url(), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("contacting the Kubernetes API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("reading Kubernetes API response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("secret %s/%s not found: the agent chart creates it", s.Namespace, s.Name)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("kubernetes API %s secret %s/%s: %d", method, s.Namespace, s.Name, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Load implements KeyStore.
func (s *SecretStore) Load(ctx context.Context) (State, error) {
	var secret struct {
		Data map[string][]byte `json:"data"` // base64 in JSON
	}
	if err := s.do(ctx, http.MethodGet, nil, &secret); err != nil {
		return State{}, err
	}
	s.mu.Lock()
	s.last = secret.Data
	s.mu.Unlock()
	keyPEM := secret.Data[secretKeyField]
	if len(keyPEM) == 0 {
		return State{}, ErrNoState
	}
	key, err := pki.ParseKeyPEM(keyPEM)
	if err != nil {
		return State{}, fmt.Errorf("parsing key: %w", err)
	}
	st := State{Key: key}
	if certPEM := secret.Data[secretCertField]; len(certPEM) > 0 {
		if st.Chain, err = pki.ParseCertsPEM(certPEM); err != nil {
			return State{}, fmt.Errorf("parsing certificate: %w", err)
		}
	}
	if nextPEM := secret.Data[secretNextField]; len(nextPEM) > 0 {
		if st.Next, err = pki.ParseKeyPEM(nextPEM); err != nil {
			return State{}, fmt.Errorf("parsing pending renewal key: %w", err)
		}
	}
	return st, nil
}

// Save implements KeyStore. One merge-patch updates key, certificate and the
// pending next key together, so the Secret never holds a mixed state.
func (s *SecretStore) Save(ctx context.Context, st State) error {
	keyPEM, err := pki.EncodeKeyPEM(st.Key)
	if err != nil {
		return err
	}
	var certPEM, nextPEM []byte
	if len(st.Chain) > 0 {
		certPEM = pki.EncodeCertsPEM(st.Chain...)
	}
	if st.Next != nil {
		if nextPEM, err = pki.EncodeKeyPEM(st.Next); err != nil {
			return err
		}
	}
	want := map[string][]byte{secretKeyField: keyPEM, secretCertField: certPEM, secretNextField: nextPEM}
	s.mu.Lock()
	unchanged := true
	for k, v := range want {
		if !bytes.Equal(s.last[k], v) {
			unchanged = false
		}
	}
	s.mu.Unlock()
	if unchanged {
		return nil
	}
	data := map[string]any{}
	for k, v := range want {
		if v == nil {
			data[k] = nil // merge-patch: delete the field
		} else {
			data[k] = v
		}
	}
	return s.patch(ctx, data, want)
}

// Clear implements KeyStore.
func (s *SecretStore) Clear(ctx context.Context) error {
	return s.patch(ctx, map[string]any{secretKeyField: nil, secretCertField: nil, secretNextField: nil}, map[string][]byte{})
}

func (s *SecretStore) patch(ctx context.Context, data map[string]any, now map[string][]byte) error {
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	if err = s.do(ctx, http.MethodPatch, body, nil); err != nil {
		return err
	}
	s.mu.Lock()
	s.last = now
	s.mu.Unlock()
	return nil
}
