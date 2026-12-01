package priv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

func TestSalt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := LoadSalt(dir)
	if err != nil || len(a) != saltSize {
		t.Fatalf("salt %x, %v", a, err)
	}
	fi, err := os.Stat(filepath.Join(dir, "salt"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("salt file mode %v, %v", fi.Mode(), err)
	}
	b, err := LoadSalt(dir)
	if err != nil || !bytes.Equal(a, b) {
		t.Error("salt not stable across runs")
	}
	if err := os.WriteFile(filepath.Join(dir, "salt"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadSalt(dir); err != nil || bytes.Equal(c, a) || len(c) != saltSize {
		t.Errorf("a damaged salt should be replaced: %x %v", c, err)
	}
	if _, err := LoadSalt("/does/not/exist"); err == nil {
		t.Error("salt created in a missing directory")
	}
	unreadable := t.TempDir()
	if err := os.Mkdir(filepath.Join(unreadable, "salt"), 0o700); err != nil { // a directory where the file should be
		t.Fatal(err)
	}
	if _, err := LoadSalt(unreadable); err == nil {
		t.Error("an unreadable salt was accepted")
	}
}

func TestFingerprinter(t *testing.T) {
	t.Parallel()
	f1, f2 := Fingerprinter([]byte("salt-one")), Fingerprinter([]byte("salt-two"))
	a := f1("K10token")
	if !strings.HasPrefix(a, "[redacted hmac:") || len(a) != len("[redacted hmac:]")+16 || strings.Contains(a, "K10token") {
		t.Errorf("fingerprint %q", a)
	}
	if f1("K10token") != a || f1("other") == a || f2("K10token") == a {
		t.Error("fingerprints must be stable per salt, differ per value and per salt")
	}
}

func TestServe(t *testing.T) {
	t.Parallel()
	root := fstest.MapFS{
		"etc/rancher/k3s/config.yaml": {Data: []byte("token: K10secret\nnode-label: [a]\n"), Mode: 0o600},
		"etc/chrony.conf":             {Data: []byte("pool x\n")},
	}
	dir := t.TempDir()
	var out bytes.Buffer
	if err := Serve(t.Context(), &out, osinv.Sources{Root: root, ManagedPaths: []string{"etc/chrony.conf", "etc/rancher/k3s/config.yaml"}}, dir); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "K10secret") {
		t.Fatalf("secret in the helper's report: %s", out.String())
	}
	var p osinv.Privileged
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	tok, _ := p.Configs["k3s"].Config["token"].(string)
	if !strings.HasPrefix(tok, "[redacted hmac:") || len(p.ManagedFiles) != 2 {
		t.Errorf("report = %+v", p)
	}
	for _, f := range p.ManagedFiles { // sorted: chrony.conf, then the k3s config
		if f.Path == "/etc/rancher/k3s/config.yaml" && (f.SHA256 != "" || f.Size != 0 || f.HMAC == "") {
			t.Errorf("the root-only k3s config got a plain hash or size: %+v", f)
		}
	}
	if err := Serve(t.Context(), &out, osinv.Sources{Root: root}, "/does/not/exist"); err == nil {
		t.Error("served without a salt")
	}
}

// serveOnce answers one connection on a unix socket with reply.
func serveOnce(t *testing.T, reply string, delay time.Duration) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "p.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		time.Sleep(delay)
		_, _ = c.Write([]byte(reply))
	}()
	return sock
}

func TestClient(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	good, _ := json.Marshal(osinv.Privileged{Version: osinv.PrivilegedVersion, Snapshots: []osinv.Snapshot{{Number: 3}}})
	p, err := Client{Socket: serveOnce(t, string(good), 0)}.Privileged(ctx)
	if err != nil || len(p.Snapshots) != 1 {
		t.Fatalf("report %+v, %v", p, err)
	}
	if _, err := (Client{Socket: filepath.Join(t.TempDir(), "none.sock")}).Privileged(ctx); !errors.Is(err, osinv.ErrNoHelper) {
		t.Errorf("no socket: %v", err)
	}
	if _, err := (Client{Socket: serveOnce(t, "not json", 0)}).Privileged(ctx); err == nil {
		t.Error("garbage accepted")
	}
	if _, err := (Client{Socket: serveOnce(t, `{"version":99}`, 0)}).Privileged(ctx); err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Errorf("wrong version: %v", err)
	}
	if _, err := (Client{Socket: serveOnce(t, string(good), time.Second), Timeout: 50 * time.Millisecond}).Privileged(ctx); err == nil {
		t.Error("timeout not enforced")
	}
	notSock := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(notSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Client{Socket: notSock}).Privileged(ctx); err == nil || errors.Is(err, osinv.ErrNoHelper) {
		t.Errorf("a non-socket should be an error, not 'no helper': %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := (Client{}).Privileged(cancelled); err == nil {
		t.Error("default socket with a cancelled context succeeded")
	}
}
