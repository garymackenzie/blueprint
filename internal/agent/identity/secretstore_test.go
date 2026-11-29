package identity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/pki"
)

// fakeAPI is a Kubernetes API server holding one Secret.
type fakeAPI struct {
	mu      sync.Mutex
	data    map[string][]byte
	patches int
	auths   []string
	missing bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	if r.URL.Path != "/api/v1/namespaces/blueprint-system/secrets/bp-agent-identity" || f.missing {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.data})
	case http.MethodPatch:
		if r.Header.Get("Content-Type") != "application/merge-patch+json" {
			http.Error(w, "bad content type", http.StatusUnsupportedMediaType)
			return
		}
		var p struct {
			Data map[string]*[]byte `json:"data"`
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.patches++
		for k, v := range p.Data {
			if v == nil {
				delete(f.data, k)
			} else {
				f.data[k] = *v
			}
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func TestSecretStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	api := &fakeAPI{data: map[string][]byte{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	n := 0
	s := &SecretStore{
		API: srv.URL, Namespace: "blueprint-system", Name: "bp-agent-identity", HTTP: srv.Client(),
		Token: func() (string, error) { n++; return "tok" + string(rune('0'+n%10)), nil },
	}

	if _, err := s.Load(ctx); !errors.Is(err, ErrNoState) {
		t.Fatalf("empty secret: %v", err)
	}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, State{Key: key}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx)
	if err != nil || fp(t, got.Key) != fp(t, key) || len(got.Chain) != 0 {
		t.Fatalf("pending state: %v", err)
	}
	// With a certificate.
	hub := newFakeHub(t, func() time.Time { return t0 })
	chain, err := hub.issue(key, hub.id)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, State{Key: key, Chain: chain}); err != nil {
		t.Fatal(err)
	}
	patches := api.patches
	if err = s.Save(ctx, State{Key: key, Chain: chain}); err != nil || api.patches != patches {
		t.Fatalf("unchanged save wrote to the API: %v (%d patches)", err, api.patches)
	}
	got, err = s.Load(ctx)
	if err != nil || len(got.Chain) == 0 || got.Next != nil {
		t.Fatalf("with chain: %v", err)
	}
	// A pending renewal key is saved with the rest (lost-reply safety) and
	// removed once the renewal is stored.
	next, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, State{Key: key, Chain: chain, Next: next}); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Load(ctx); err != nil || got.Next == nil || fp(t, got.Next) != fp(t, next) {
		t.Fatalf("pending next key not stored: %v", err)
	}
	if err = s.Save(ctx, State{Key: next, Chain: chain}); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Load(ctx); err != nil || got.Next != nil || fp(t, got.Key) != fp(t, next) {
		t.Fatalf("next key not cleared after renewal: %v", err)
	}
	api.data[secretNextField] = []byte("garbage")
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("garbage next key accepted")
	}
	delete(api.data, secretNextField)
	if id, _, ok := got.Identity(); !ok || id.GetNode() != "pi-1" {
		t.Fatal("identity not read from stored certificate")
	}
	// Projected tokens rotate: every request reads the current one.
	if api.auths[0] == api.auths[len(api.auths)-1] || !strings.HasPrefix(api.auths[0], "Bearer tok") {
		t.Fatalf("token not re-read per request: %v", api.auths)
	}
	if err = s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrNoState) {
		t.Fatalf("after clear: %v", err)
	}
	api.data[secretKeyField] = []byte("garbage")
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("garbage key accepted")
	}
	api.missing = true
	if _, err = s.Load(ctx); err == nil || !strings.Contains(err.Error(), "chart creates it") {
		t.Fatalf("missing secret: %v", err)
	}
	s.Token = func() (string, error) { return "", errors.New("no token file") }
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("missing token accepted")
	}
	if _, err = InClusterSecretStore("bp-agent-identity"); err == nil {
		t.Fatal("in-cluster store built outside Kubernetes")
	}
}
