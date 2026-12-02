// Package redfishtest serves a static Redfish mockup over TLS for tests, in
// the layout of DMTF's Redfish-Mockup-Server ("redfish/v1/.../index.json"),
// with Basic auth and $expand of collection members.
package redfishtest

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
)

// Options change how the server behaves.
type Options struct {
	// Username and Password, if set, are required (Basic auth) on
	// everything but the service root, as on a real BMC.
	Username, Password string
	// NoExpand drops ProtocolFeaturesSupported from the service root and
	// ignores $expand, like services that don't support it.
	NoExpand bool
}

// Server is a running mockup.
type Server struct {
	*httptest.Server
	// Requests counts requests served.
	Requests atomic.Int64
}

// New serves mockup (a tree whose root holds "redfish/v1/index.json") until
// the test ends.
func New(t testing.TB, mockup fs.FS, opts Options) *Server {
	t.Helper()
	s := &Server{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Requests.Add(1)
		p := strings.TrimSuffix(r.URL.Path, "/")
		if opts.Username != "" && p != "/redfish/v1" {
			u, pw, ok := r.BasicAuth()
			if !ok || u != opts.Username || pw != opts.Password {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
		}
		doc, ok := load(mockup, p)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if p == "/redfish/v1" && opts.NoExpand {
			delete(doc, "ProtocolFeaturesSupported")
		}
		if !opts.NoExpand && strings.Contains(r.URL.RawQuery, "$expand") {
			expand(mockup, doc)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(s.Close)
	return s
}

// expand replaces a collection's member references with the members.
func expand(mockup fs.FS, doc map[string]any) {
	members, _ := doc["Members"].([]any)
	for i, m := range members {
		mm, _ := m.(map[string]any)
		ref, _ := mm["@odata.id"].(string)
		if full, ok := load(mockup, ref); ok {
			members[i] = full
		}
	}
}

func load(mockup fs.FS, p string) (map[string]any, bool) {
	b, err := fs.ReadFile(mockup, path.Join(strings.TrimPrefix(p, "/"), "index.json"))
	if err != nil {
		return nil, false
	}
	var doc map[string]any
	if json.Unmarshal(b, &doc) != nil {
		return nil, false
	}
	return doc, true
}
