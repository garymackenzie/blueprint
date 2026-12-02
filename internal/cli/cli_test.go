package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// fakeHub records the last admin API request and replies with a canned body.
type fakeHub struct {
	mu     sync.Mutex
	method string
	path   string
	auth   string
	body   string
	code   int
	reply  string
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(r.Body)
	f.method, f.path, f.auth, f.body = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)
	code := f.code
	if code == 0 {
		code = http.StatusOK
	}
	w.WriteHeader(code)
	_, _ = io.WriteString(w, f.reply)
}

func runBP(t *testing.T, hub *fakeHub, args ...string) (int, string, string) {
	t.Helper()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	env := map[string]string{"BP_HUB_API_URL": srv.URL, "BP_API_TOKEN": "tok"}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] })
	return code, out.String(), errOut.String()
}

func TestHelpVersionAndUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"help"}, {"--help"}} {
		if code, out, _ := runBP(t, &fakeHub{}, args...); code != 0 || !strings.Contains(out, "bp token create") {
			t.Errorf("%v: %d %q", args, code, out)
		}
	}
	if code, out, _ := runBP(t, &fakeHub{}, "version"); code != 0 || !strings.HasPrefix(out, "bp ") {
		t.Errorf("version: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"frobnicate"},
		{"token"},
		{"token", "create"},
		{"token", "revoke"},
		{"registrations", "approve"},
		{"--bogus"},
		{"token", "create", "--fleet", "f", "--max-uses", "lots"},
		{"ca", "init"},
	} {
		if code, _, errOut := runBP(t, &fakeHub{}, args...); code != 2 || !strings.Contains(errOut, "bp help") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
}

func TestTokenCreate(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{code: http.StatusCreated, reply: `{"id":"0123456789abcdef","token":"bpr_0123456789abcdef.SECRET","expires_at":"2026-12-28T12:00:00Z"}`}
	code, out, errOut := runBP(t, hub, "token", "create", "--fleet", "retail", "--site", "store-1", "--max-uses", "50", "--expires-in", "720h", "--description", "image v1")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if hub.method != http.MethodPost || hub.path != "/api/v1/registration-tokens" || hub.auth != "Bearer tok" {
		t.Fatalf("request: %s %s %q", hub.method, hub.path, hub.auth)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(hub.body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent["fleet"] != "retail" || sent["site"] != "store-1" || sent["max_uses"] != float64(50) || sent["expires_in"] != "720h" {
		t.Fatalf("body: %v", sent)
	}
	for _, want := range []string{"BP_REGISTRATION_TOKEN=bpr_0123456789abcdef.SECRET", "BP_HUB_URL=http://127.0.0.1", "2026-12-28", "bp token revoke 0123456789abcdef", "WARNING"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// With an address other machines can reach, no warning.
	_, out, _ = runBP(t, hub, "token", "create", "--fleet", "retail", "--agent-hub-url", "https://hub.example.com")
	if !strings.Contains(out, "BP_HUB_URL=https://hub.example.com") || strings.Contains(out, "WARNING") || strings.Contains(out, "BP_ALLOW_INSECURE_HUB") {
		t.Errorf("agent hub url: %s", out)
	}
	// A plain-http address on the network: the lab switch is printed too.
	_, out, _ = runBP(t, hub, "token", "create", "--fleet", "retail", "--agent-hub-url", "http://192.168.1.10:8080")
	if !strings.Contains(out, "BP_ALLOW_INSECURE_HUB=true") || !strings.Contains(out, "lab only") {
		t.Errorf("lab switch not printed: %s", out)
	}
}

func TestHubErrors(t *testing.T) {
	t.Parallel()
	code, _, errOut := runBP(t, &fakeHub{code: http.StatusUnauthorized, reply: `{"error":"unauthenticated"}`}, "registrations", "list")
	if code != 1 || !strings.Contains(errOut, "unauthenticated") || !strings.Contains(errOut, "BP_API_TOKEN") {
		t.Fatalf("401: %d %q", code, errOut)
	}
	code, _, errOut = runBP(t, &fakeHub{code: http.StatusConflict, reply: `{"error":"identity is already assigned to another machine"}`}, "registrations", "approve", "x")
	if code != 1 || !strings.Contains(errOut, "already assigned") {
		t.Fatalf("409: %d %q", code, errOut)
	}
	code, _, errOut = runBP(t, &fakeHub{code: http.StatusBadGateway, reply: `<html>`}, "token", "revoke", "x")
	if code != 1 || !strings.Contains(errOut, "Bad Gateway") {
		t.Fatalf("non-JSON error: %d %q", code, errOut)
	}
	var out, stderr bytes.Buffer
	code = Run(context.Background(), []string{"--hub", "http://127.0.0.1:1", "token", "revoke", "x"}, strings.NewReader(""), &out, &stderr, func(string) string { return "" })
	if code != 1 || !strings.Contains(stderr.String(), "contacting hub") {
		t.Fatalf("unreachable: %d %q", code, stderr.String())
	}
}

func TestRegistrationsCommands(t *testing.T) {
	t.Parallel()
	created := time.Now().Add(-90 * time.Minute).UTC().Format(time.RFC3339)
	hub := &fakeHub{reply: `{"registrations":[{"id":"r1","status":"pending","reason":"awaiting approval","mode":"node",
		"identity":{"fleet":"retail","site":"store-1","node":"pos-01"},"created_at":"` + created + `",
		"facts":{"serial":"CZJ1","hostname":"pos-01"}},
		{"id":"r2","status":"pending","mode":"node","identity":{"fleet":"retail"},"created_at":"` + created + `",
		"facts":{"macs":["aa:bb:cc:dd:ee:ff"]},"via_relay":"retail/store-1/c1/_"}]}`}
	code, out, _ := runBP(t, hub, "registrations", "list")
	if code != 0 || hub.path != "/api/v1/registrations?status=pending" ||
		!strings.Contains(out, "fleet=retail site=store-1 node=pos-01") || !strings.Contains(out, "aa:bb:cc:dd:ee:ff") || !strings.Contains(out, "1h30m") ||
		!strings.Contains(out, "retail/store-1/c1/_") || !strings.Contains(out, "direct") {
		t.Fatalf("list: %d %s\n%s", code, hub.path, out)
	}
	if code, out, _ = runBP(t, &fakeHub{reply: `{"registrations":[]}`}, "registrations", "list", "--status", "issued"); code != 0 || !strings.Contains(out, "No issued registrations") {
		t.Fatalf("empty list: %q", out)
	}

	hub = &fakeHub{reply: `{"id":"r1","mode":"node","identity":{"fleet":"retail","site":"store-1","node":"pos-01"}}`}
	if code, out, _ = runBP(t, hub, "registrations", "approve", "r1"); code != 0 || hub.path != "/api/v1/registrations/r1/approve" || hub.body != "" ||
		!strings.Contains(out, "(node agent) as fleet=retail site=store-1 node=pos-01") {
		t.Fatalf("approve suggestion: %d %q body=%q", code, out, hub.body)
	}
	// Flags may follow the ID, in either --flag value or --flag=value form.
	if code, _, _ = runBP(t, hub, "registrations", "approve", "r1", "--node", "till-1", "--cluster=edge"); code != 0 ||
		!strings.Contains(hub.body, `"node":"till-1"`) || !strings.Contains(hub.body, `"cluster":"edge"`) {
		t.Fatalf("approve override: %d %q", code, hub.body)
	}
	if code, out, _ = runBP(t, hub, "registrations", "reject", "r/../1"); code != 0 || hub.path != "/api/v1/registrations/r%2F..%2F1/reject" || !strings.Contains(out, "Rejected") {
		t.Fatalf("reject (escaped id): %d %s %q", code, hub.path, out)
	}
	if code, out, _ = runBP(t, hub, "token", "revoke", "abc"); code != 0 || hub.method != http.MethodDelete || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %d %q", code, out)
	}
}

func TestInventoryImport(t *testing.T) {
	t.Parallel()
	csv := "serial,mac,fleet,site,cluster,node,site_group\nS1,,retail,s,,n,\n"
	file := filepath.Join(t.TempDir(), "machines.csv")
	if err := os.WriteFile(file, []byte(csv), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := &fakeHub{reply: `{"imported":1}`}
	if code, out, _ := runBP(t, hub, "inventory", "import", file); code != 0 || hub.body != csv || !strings.Contains(out, "Imported 1") {
		t.Fatalf("import: %d %q", code, out)
	}
	if code, _, errOut := runBP(t, hub, "inventory", "import", file+".missing"); code != 1 || !strings.Contains(errOut, "reading inventory") {
		t.Fatalf("missing file: %d %q", code, errOut)
	}
}

// bp ca init output loads as a managed CA in the hub.
func TestCAInitLoadsInHub(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ca")
	code, out, errOut := runBP(t, &fakeHub{}, "ca", "init", "--out", dir)
	if code != 0 || !strings.Contains(out, "move it offline") || !strings.Contains(out, "kubectl create secret") {
		t.Fatalf("ca init: %d %s %s", code, out, errOut)
	}
	for name, mode := range map[string]os.FileMode{"root-key.pem": 0o600, "intermediate-key.pem": 0o600, "root.pem": 0o644} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", name, fi, err)
		}
	}
	authority, err := ca.Load(ca.Config{Mode: ca.ModeManaged, CertFile: filepath.Join(dir, "intermediate.pem"), KeyFile: filepath.Join(dir, "intermediate-key.pem")}, time.Now())
	if err != nil || authority.Cert.Subject.CommonName != "Blueprint intermediate CA" || len(authority.Chain) != 0 {
		t.Fatalf("hub can't load bp ca init output: %v, %v", authority, err)
	}
	rootPEM, err := os.ReadFile(filepath.Join(dir, "root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if roots, parseErr := pki.ParseCertsPEM(rootPEM); parseErr != nil || authority.Cert.CheckSignatureFrom(roots[0]) != nil {
		t.Fatalf("intermediate not signed by root.pem: %v", parseErr)
	}
	// Never overwrite an existing CA.
	if code, _, errOut = runBP(t, &fakeHub{}, "ca", "init", "--out", dir); code != 1 || !strings.Contains(errOut, "refusing to overwrite") {
		t.Fatalf("second init: %d %q", code, errOut)
	}
}

func TestWriteNewFilesCleansUpOnFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "c"), []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := writeNewFiles(dir, []newFile{{"a", []byte("1"), 0o600}, {"b", []byte("2"), 0o600}, {"c", []byte("3"), 0o600}})
	if err == nil || !strings.Contains(err.Error(), "writing c") {
		t.Fatalf("err = %v", err)
	}
	for _, name := range []string{"a", "b"} {
		if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s left behind after a failed write", name)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "c")); string(b) != "existing" {
		t.Error("existing file was overwritten")
	}
}

func TestAgentsRevoke(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{code: http.StatusNoContent}
	code, out, _ := runBP(t, hub, "agents", "revoke", "--fleet", "lab", "--site", "ship", "--node", "bridge-1")
	if code != 0 || hub.path != "/api/v1/agents/revoke" || !strings.Contains(hub.body, `"node":"bridge-1"`) || !strings.Contains(out, "fleet=lab site=ship node=bridge-1") {
		t.Fatalf("revoke: %d %s %q %q", code, hub.path, hub.body, out)
	}
	if code, _, _ = runBP(t, hub, "agents", "revoke", "--fleet", "lab", "--site", "ship"); code != 2 {
		t.Fatalf("missing node/cluster: %d", code)
	}
	if code, _, _ = runBP(t, hub, "agents", "revoke", "--fleet", "lab", "--bogus"); code != 2 {
		t.Fatalf("bad flag: %d", code)
	}
}

func TestAPITokenCommands(t *testing.T) {
	t.Parallel()
	hub := &fakeHub{code: http.StatusCreated, reply: `{"id":"0123456789abcdef","name":"ci","role":"viewer","fleets":["edge"],"token":"bpt_0123456789abcdef.secret","expires_at":"2027-01-01T00:00:00Z"}`}
	code, out, _ := runBP(t, hub, "api-token", "create", "--name", "ci", "--fleet", "edge, lab", "--expires-in", "720h")
	if code != 0 || hub.path != "/api/v1/api-tokens" || !strings.Contains(hub.body, `"fleets":["edge","lab"]`) || !strings.Contains(hub.body, `"role":"viewer"`) ||
		!strings.Contains(out, "bpt_0123456789abcdef.secret") || !strings.Contains(out, "fleets: edge") {
		t.Fatalf("create: %d %q %q", code, hub.body, out)
	}
	if c, _, _ := runBP(t, hub, "api-token", "create"); c != 2 {
		t.Errorf("create without --name: %d", c)
	}
	hub = &fakeHub{reply: `{"tokens":[{"id":"a","name":"ci","role":"viewer","fleets":[],"created_by":"x","created_at":"2026-01-01T00:00:00Z"},
		{"id":"b","name":"old","role":"admin","fleets":["edge"],"revoked_at":"2026-01-02T00:00:00Z","created_at":"2026-01-01T00:00:00Z"},
		{"id":"c","name":"exp","role":"viewer","fleets":[],"expires_at":"2020-01-02T00:00:00Z","created_at":"2020-01-01T00:00:00Z"}]}`}
	code, out, _ = runBP(t, hub, "api-token", "list")
	if code != 0 || !strings.Contains(out, "revoked") || !strings.Contains(out, "expired") || !strings.Contains(out, "active") || !strings.Contains(out, "all") {
		t.Fatalf("list: %d %q", code, out)
	}
	hub = &fakeHub{code: http.StatusNoContent}
	if code, out, _ := runBP(t, hub, "api-token", "revoke", "abc"); code != 0 || hub.method != http.MethodDelete || hub.path != "/api/v1/api-tokens/abc" || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %d %s %s %q", code, hub.method, hub.path, out)
	}
	if code, _, _ := runBP(t, hub, "api-token", "revoke"); code != 2 {
		t.Errorf("revoke without ID: %d", code)
	}
	hub = &fakeHub{reply: `{"name":"gary","role":"admin","fleets":[]}`}
	if code, out, _ := runBP(t, hub, "whoami"); code != 0 || !strings.Contains(out, "gary (admin, fleets: all)") {
		t.Fatalf("whoami: %d %q", code, out)
	}
	for _, args := range [][]string{{"api-token", "list", "x"}, {"whoami", "x"}} {
		if code, _, _ := runBP(t, hub, args...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
	hub = &fakeHub{code: http.StatusForbidden, reply: `{"error":"forbidden"}`}
	for _, args := range [][]string{{"api-token", "create", "--name", "x"}, {"api-token", "list"}, {"api-token", "revoke", "x"}, {"whoami"}} {
		if code, _, _ := runBP(t, hub, args...); code != 1 {
			t.Errorf("%v with hub refusing: %d", args, code)
		}
	}
}
