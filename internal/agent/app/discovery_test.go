package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
)

func TestHTTPDiscovery(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sa-token" {
			http.Error(w, "unauthorised", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1":
			_, _ = w.Write([]byte(`{"groupVersion":"v1","resources":[{"name":"pods"},{"name":"nodes"}]}`))
		case "/apis/apps/v1":
			_, _ = w.Write([]byte(`{"groupVersion":"apps/v1","resources":[{"name":"deployments"}]}`))
		case "/apis/broken/v1":
			_, _ = w.Write([]byte(`{not json`))
		case "/apis/flaky/v1":
			http.Error(w, "down", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	d, err := newHTTPDiscovery(&rest.Config{Host: srv.URL, BearerToken: "sa-token"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	l, err := d.ServerResourcesForGroupVersion(ctx, "v1")
	if err != nil || len(l.APIResources) != 2 || l.APIResources[0].Name != "pods" {
		t.Errorf("core v1 = %+v, %v", l, err)
	}
	if l, err = d.ServerResourcesForGroupVersion(ctx, "apps/v1"); err != nil || l.APIResources[0].Name != "deployments" {
		t.Errorf("apps/v1 = %+v, %v", l, err)
	}
	if _, err = d.ServerResourcesForGroupVersion(ctx, "longhorn.io/v1beta2"); !apierrors.IsNotFound(err) {
		t.Errorf("absent group: err = %v, want NotFound", err)
	}
	if _, err = d.ServerResourcesForGroupVersion(ctx, "broken/v1"); err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Errorf("bad JSON: err = %v", err)
	}
	if _, err = d.ServerResourcesForGroupVersion(ctx, "flaky/v1"); err == nil || apierrors.IsNotFound(err) {
		t.Errorf("server error: err = %v, want a non-NotFound error", err)
	}

	bare, err := newHTTPDiscovery(&rest.Config{Host: strings.TrimPrefix(srv.URL, "http://"), BearerToken: "sa-token"})
	if err != nil {
		t.Fatal(err)
	}
	if bare.base.Scheme != "https" {
		t.Errorf("host without scheme parsed as %s", bare.base)
	}
	if _, err := newHTTPDiscovery(&rest.Config{Host: "https://h", TLSClientConfig: rest.TLSClientConfig{CAFile: "/does/not/exist"}}); err == nil {
		t.Error("missing CA file accepted")
	}
}
