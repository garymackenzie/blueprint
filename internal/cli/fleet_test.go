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
)

// routeHub answers by path (without query) and records requests.
type routeHub struct {
	mu     sync.Mutex
	routes map[string]string
	seen   []string
	auth   []string
}

func (h *routeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, r.URL.RequestURI())
	h.auth = append(h.auth, r.Header.Get("Authorization"))
	key := r.URL.Path
	if c := r.URL.Query().Get("cursor"); c != "" {
		key += "#" + c
	}
	body, ok := h.routes[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
		return
	}
	_, _ = w.Write([]byte(body))
}

func runWith(t *testing.T, hub http.Handler, env map[string]string, stdin string, args ...string) (int, string, string, string) {
	t.Helper()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	env = cloneEnv(env)
	if _, ok := env["BP_HUB_API_URL"]; !ok {
		env["BP_HUB_API_URL"] = srv.URL
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(stdin), &out, &errOut, func(k string) string { return env[k] })
	return code, out.String(), errOut.String(), srv.URL
}

func cloneEnv(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

const siteJSON = `{"fleet":"lab","site":"s1","labels":{"city":"Leeds","lat":"53.8"},"clusters":1,"nodes":2,"agents":{"total":3,"online":2,"stale":1,"offline":0},
"status":"degraded","agent_list":[{"cluster":"k3s","mode":"cluster","status":"online","resources":9},
{"cluster":"k3s","node":"pi-1","mode":"node","status":"stale","syncing":true,"resync_reason":"hash_mismatch","resources":40},
{"node":"pi-2","mode":"node","status":"online","resources":3}]}`

func TestLoginLogout(t *testing.T) {
	t.Parallel()
	cfg := t.TempDir()
	hub := &routeHub{routes: map[string]string{"/api/v1/whoami": `{"name":"ann","role":"viewer","fleets":["lab"]}`}}
	env := map[string]string{"XDG_CONFIG_HOME": cfg}
	code, out, errOut, url := runWith(t, hub, env, "bpt_secret\n", "login")
	if code != 0 || !strings.Contains(out, "Signed in to") || !strings.Contains(out, "ann (viewer, fleets: lab)") {
		t.Fatalf("login: %d %q %q", code, out, errOut)
	}
	path := filepath.Join(cfg, "blueprint", "credentials.json")
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file: %v %v", fi, err)
	}
	var c credentials
	b, _ := os.ReadFile(path)
	if json.Unmarshal(b, &c) != nil || c.Token != "bpt_secret" || c.Hub != url {
		t.Fatalf("saved %+v", c)
	}
	// Later commands use the saved hub and token, with no flags or env.
	hub2 := &routeHub{routes: map[string]string{"/api/v1/whoami": `{"name":"ann","role":"viewer","fleets":[]}`}}
	srv := httptest.NewServer(hub2)
	t.Cleanup(srv.Close)
	if err := os.WriteFile(path, []byte(`{"hub":"`+srv.URL+`","token":"bpt_saved"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var o bytes.Buffer
	if c := Run(context.Background(), []string{"whoami"}, strings.NewReader(""), &o, &o, func(k string) string { return env[k] }); c != 0 || hub2.auth[0] != "Bearer bpt_saved" {
		t.Fatalf("saved credentials not used: %d %q %v", c, o.String(), hub2.auth)
	}
	// The saved token is never sent to a different hub.
	code, _, _, _ = runWith(t, hub, map[string]string{"XDG_CONFIG_HOME": cfg}, "", "whoami")
	if code != 0 || hub.auth[len(hub.auth)-1] != "" {
		t.Errorf("saved token sent to another hub: %v", hub.auth)
	}
	if code, out, _, _ := runWith(t, hub, env, "", "logout"); code != 0 || !strings.Contains(out, "Signed out") {
		t.Fatalf("logout: %d %q", code, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("credentials not removed")
	}
	if code, _, _, _ := runWith(t, hub, env, "", "logout"); code != 0 {
		t.Error("second logout failed")
	}
	// Login refusals: no token, a token the hub rejects, no home.
	if code, _, _, _ := runWith(t, hub, env, "\n", "login"); code != 2 {
		t.Errorf("empty token: %d", code)
	}
	if code, _, _, _ := runWith(t, &routeHub{}, env, "bad\n", "login"); code != 1 {
		t.Errorf("rejected token: %d", code)
	}
	if code, _, _, _ := runWith(t, hub, map[string]string{}, "x\n", "login"); code != 1 {
		t.Errorf("no home: %d", code)
	}
	if code, _, _, _ := runWith(t, hub, env, "", "login", "extra"); code != 2 {
		t.Errorf("stray argument: %d", code)
	}
	// A broken credentials file is ignored, not fatal to other commands.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _, _ := runWith(t, hub, env, "", "whoami"); code != 0 {
		t.Errorf("broken credentials file: %d", code)
	}
}

func TestSitesList(t *testing.T) {
	t.Parallel()
	seen := time.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339)
	hub := &routeHub{routes: map[string]string{
		"/api/v1/sites":    `{"sites":[{"fleet":"lab","site":"a","status":"online","agents":{"total":2,"online":2},"clusters":1,"nodes":1,"last_seen":"` + seen + `"}],"next":"c2"}`,
		"/api/v1/sites#c2": `{"sites":[{"fleet":"lab","site":"b","status":"offline","agents":{"total":1},"clusters":0,"nodes":1}],"next":""}`,
	}}
	code, out, _, _ := runWith(t, hub, nil, "", "sites", "list", "--fleet", "lab", "--status", "online", "--search", "a")
	if code != 0 || !strings.Contains(out, "lab    a     online   2/2") || !strings.Contains(out, "1m ago") || !strings.Contains(out, "never") {
		t.Fatalf("table: %d %q", code, out)
	}
	if !strings.Contains(hub.seen[0], "fleet=lab") || !strings.Contains(hub.seen[0], "status=online") || !strings.Contains(hub.seen[0], "q=a") {
		t.Errorf("query: %v", hub.seen)
	}
	code, out, _, _ = runWith(t, hub, nil, "", "sites", "list", "--limit", "1", "-o", "json")
	var sites []siteView
	if code != 0 || json.Unmarshal([]byte(out), &sites) != nil || len(sites) != 1 {
		t.Fatalf("json limit 1: %d %q", code, out)
	}
	empty := &routeHub{routes: map[string]string{"/api/v1/sites": `{"sites":[],"next":""}`}}
	if code, out, _, _ := runWith(t, empty, nil, "", "sites", "list", "-o", "json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Errorf("empty json: %q", out)
	}
	if code, _, _, _ := runWith(t, hub, nil, "", "sites", "list", "-o", "yaml"); code != 2 {
		t.Errorf("bad output: %d", code)
	}
	if code, _, _, _ := runWith(t, &routeHub{}, nil, "", "sites", "list"); code != 1 {
		t.Errorf("hub error: %d", code)
	}
}

func TestSiteGetAndNodeInventory(t *testing.T) {
	t.Parallel()
	hub := &routeHub{routes: map[string]string{
		"/api/v1/sites/lab/s1":                       siteJSON,
		"/api/v1/agents/lab/s1/k3s/pi-1/resources":   `{"resources":[{"layer":2,"kind":"Package","name":"openssh","updated_at":"2026-01-01T00:00:00Z"}],"next":"n"}`,
		"/api/v1/agents/lab/s1/k3s/pi-1/resources#n": `{"resources":[{"layer":9,"kind":"X","name":"y","namespace":"ns","updated_at":"2026-01-01T00:00:00Z"}],"next":""}`,
		"/api/v1/agents/lab/s1/-/pi-2/resources":     `{"resources":[],"next":""}`,
	}}
	code, out, _, _ := runWith(t, hub, nil, "", "site", "get", "lab/s1")
	if code != 0 || !strings.Contains(out, "degraded, 2/3 agents online") || !strings.Contains(out, "city=Leeds lat=53.8") ||
		!strings.Contains(out, "syncing (hash_mismatch)") || !strings.Contains(out, "k3s    cluster") {
		t.Fatalf("site get: %d %q", code, out)
	}
	if c, o, _, _ := runWith(t, hub, nil, "", "site", "get", "lab/s1", "-o", "json"); c != 0 || !strings.Contains(o, `"agent_list"`) {
		t.Fatalf("site get json: %d %q", c, o)
	}
	for _, bad := range []string{"lab", "lab/", "lab/s1/x"} {
		if c, _, _, _ := runWith(t, hub, nil, "", "site", "get", bad); c != 2 {
			t.Errorf("site get %q: %d", bad, c)
		}
	}
	// The node's cluster is found from the site; pages are followed.
	code, out, _, _ = runWith(t, hub, nil, "", "node", "inventory", "lab/s1/pi-1", "--layer", "OS", "--kind", "Package", "--search", "ssh")
	if code != 0 || !strings.Contains(out, "os     Package  openssh") || !strings.Contains(out, "9      X        y        ns") {
		t.Fatalf("node inventory: %d %q", code, out)
	}
	if q := hub.seen[len(hub.seen)-2]; !strings.Contains(q, "layer=2") || !strings.Contains(q, "kind=Package") || !strings.Contains(q, "q=ssh") {
		t.Errorf("query: %s", q)
	}
	// A node outside a cluster uses "-".
	if code, out, _, _ := runWith(t, hub, nil, "", "node", "inventory", "lab/s1/pi-2", "-o", "json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("node without cluster: %d %q", code, out)
	}
	for args, want := range map[string]int{
		"lab/s1/ghost":            1,
		"lab/s1":                  2,
		"lab/s1/pi-1 --layer sky": 2,
		"lab/s1/pi-1 -o xml":      2,
		"lab/nope/pi-1":           1,
	} {
		if code, _, _, _ := runWith(t, hub, nil, "", append([]string{"node", "inventory"}, strings.Fields(args)...)...); code != want {
			t.Errorf("node inventory %s: %d, want %d", args, code, want)
		}
	}
	if code, _, _, _ := runWith(t, hub, nil, "", "site", "get", "lab/s1", "-o", "xml"); code != 2 {
		t.Errorf("site get bad output: %d", code)
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{"": 0, "os": 2, "K8S": 3, "workloads": 6, "7": 7} {
		if got, err := parseLayer(in); err != nil || got != want {
			t.Errorf("parseLayer(%q) = %d, %v", in, got, err)
		}
	}
	now := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	e := env{now: func() time.Time { return now }}
	for d, want := range map[time.Duration]string{5 * time.Second: "5s ago", 3 * time.Minute: "3m ago", 5 * time.Hour: "5h ago", 72 * time.Hour: "3d ago"} {
		at := now.Add(-d)
		if got := e.ago(&at); got != want {
			t.Errorf("ago(%v) = %q", d, got)
		}
	}
	if _, err := credentialsPath(func(string) string { return "" }); err == nil {
		t.Error("no home accepted")
	}
	if p, _ := credentialsPath(func(k string) string { return map[string]string{"HOME": "/h"}[k] }); p != "/h/.config/blueprint/credentials.json" {
		t.Errorf("path = %s", p)
	}
}

func TestSiteLabel(t *testing.T) {
	t.Parallel()
	var got []byte
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/sites/lab/s1/labels" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"labels":{"lon":"-0.12","lat":"51.5"}}`))
	})
	code, out, _, _ := runWith(t, hub, nil, "", "site", "label", "lab/s1", "lat=51.5", "lon=-0.12", "old=")
	if code != 0 || out != "lab/s1 labels: lat=51.5 lon=-0.12\n" || !strings.Contains(string(got), `"old":""`) {
		t.Fatalf("site label: %d %q %s", code, out, got)
	}
	for _, args := range [][]string{{"lab/s1"}, {"lab", "a=b"}, {"lab/s1", "novalue"}, {"lab/s1", "=x"}} {
		if code, _, _, _ := runWith(t, hub, nil, "", append([]string{"site", "label"}, args...)...); code != 2 {
			t.Errorf("site label %v: %d", args, code)
		}
	}
	if code, _, _, _ := runWith(t, hub, nil, "", "site", "label", "lab/other", "a=b"); code != 1 {
		t.Errorf("hub refusal: %d", code)
	}
}
