package gitsync

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestWebhook(t *testing.T) {
	t.Parallel()
	secretFile := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(secretFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withHook := &Syncer{Cfg: FleetConfig{Fleet: "retail", WebhookSecretFile: secretFile}}
	noHook := &Syncer{Cfg: FleetConfig{Fleet: "lab"}}
	r := NewRunner(newMemStates(), nil, withHook, noHook)
	body := []byte(`{"ref":"refs/heads/main"}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	woken := func() bool {
		select {
		case <-r.wake["retail"]:
			return true
		default:
			return false
		}
	}

	for name, h := range map[string]http.Header{
		"github": {"X-Hub-Signature-256": {"sha256=" + sig}},
		"gitea":  {"X-Gitea-Signature": {sig}},
		"gitlab": {"X-Gitlab-Token": {"s3cret"}},
	} {
		if err := r.Webhook("retail", h, body); err != nil || !woken() {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, h := range map[string]http.Header{
		"none":        {},
		"wrong hmac":  {"X-Hub-Signature-256": {"sha256=" + sig[:63] + "0"}},
		"not hex":     {"X-Hub-Signature-256": {"sha256=zz"}},
		"short":       {"X-Gitea-Signature": {sig[:10]}},
		"wrong token": {"X-Gitlab-Token": {"s3cre"}},
		"other body":  {"X-Hub-Signature-256": {"sha256=" + hex.EncodeToString(sha256.New().Sum(nil))}},
	} {
		if err := r.Webhook("retail", h, body); !errors.Is(err, ErrBadSignature) || woken() {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, fleet := range []string{"lab", "other"} {
		if err := r.Webhook(fleet, http.Header{"X-Gitlab-Token": {""}}, body); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s: %v", fleet, err)
		}
	}
	if err := os.WriteFile(secretFile, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Webhook("retail", http.Header{"X-Gitlab-Token": {""}}, body); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("empty secret: %v", err)
	}
	if err := os.Remove(secretFile); err != nil {
		t.Fatal(err)
	}
	if err := r.Webhook("retail", http.Header{}, body); err == nil || errors.Is(err, ErrBadSignature) {
		t.Errorf("missing secret file: %v", err)
	}
}
