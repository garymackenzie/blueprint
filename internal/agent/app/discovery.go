package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// httpDiscovery answers which resources an API group/version serves with
// one GET (k8s.Discovery). client-go's discovery client would link every
// typed Kubernetes API into the agent.
type httpDiscovery struct {
	base   *url.URL
	client *http.Client
}

func newHTTPDiscovery(cfg *rest.Config) (*httpDiscovery, error) {
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating Kubernetes HTTP client: %w", err)
	}
	host := cfg.Host
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	base, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("parsing Kubernetes API host: %w", err)
	}
	return &httpDiscovery{base: base, client: client}, nil
}

// discoveryTimeout bounds one discovery request.
const discoveryTimeout = 30 * time.Second

// maxDiscoveryBytes bounds a discovery response (the largest built-in group
// is well under 100 KiB).
const maxDiscoveryBytes = 4 << 20

// ServerResourcesForGroupVersion implements k8s.Discovery.
func (d *httpDiscovery) ServerResourcesForGroupVersion(ctx context.Context, gv string) (*metav1.APIResourceList, error) {
	path := "/apis/" + gv
	if gv == "v1" {
		path = "/api/v1"
	}
	u := d.base.JoinPath(path)
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("discovering %s: %w", gv, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discovering %s: %w", gv, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovering %s: %s", gv, resp.Status)
	}
	var list metav1.APIResourceList
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryBytes)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decoding discovery for %s: %w", gv, err)
	}
	return &list, nil
}
