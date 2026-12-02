package gitsync

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

// ErrBadSignature means a webhook didn't prove it knows the fleet's
// secret.
var ErrBadSignature = errors.New("webhook signature doesn't match")

// Webhook checks a forge's push notification for the fleet and, when it
// is authentic, wakes the fleet's sync now (ADR-0023). The body is never
// parsed: a forged or replayed hook can at most cause one more fetch.
//
// It accepts an HMAC-SHA256 of the body in X-Hub-Signature-256
// ("sha256=<hex>", GitHub and Gitea) or X-Gitea-Signature ("<hex>"), or
// the secret itself in X-Gitlab-Token (GitLab), compared in constant time.
// A fleet without Git sync or without a webhook secret is
// ErrNotConfigured.
func (r *Runner) Webhook(fleet string, h http.Header, body []byte) error {
	s := r.syncers[fleet]
	if s == nil || s.Cfg.WebhookSecretFile == "" {
		return ErrNotConfigured
	}
	secret, err := readSecret(s.Cfg.WebhookSecretFile)
	if err != nil {
		return err
	}
	if secret == "" {
		return ErrNotConfigured
	}
	if !signed(secret, h, body) {
		return ErrBadSignature
	}
	r.Wake(fleet)
	return nil
}

func signed(secret string, h http.Header, body []byte) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body) // a hash never fails
	want := mac.Sum(nil)
	for _, v := range []string{strings.TrimPrefix(h.Get("X-Hub-Signature-256"), "sha256="), h.Get("X-Gitea-Signature")} {
		if got, err := hex.DecodeString(v); err == nil && len(got) == len(want) && hmac.Equal(got, want) {
			return true
		}
	}
	if tok := h.Get("X-Gitlab-Token"); tok != "" {
		return subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1
	}
	return false
}
