//go:build integration

package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

func TestSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedRegistrations(t).Pool
	s, tokens := &Sessions{Pool: pool}, &APITokens{Pool: pool}
	now := time.Now().UTC()
	_, tid, th, _ := rbac.NewToken()
	if err := tokens.Create(ctx, rbac.Token{ID: tid, Name: "ann", Grant: rbac.Grant{Role: rbac.Viewer}, SecretHash: th, CreatedBy: "t", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	id := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	if err := s.Create(ctx, id("a"), rbac.Session{TokenID: tid, Name: "ann", Grant: rbac.Grant{Role: rbac.Viewer, Fleets: []string{"lab"}}, ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, id("dev"), rbac.Session{Name: "dev-token", Grant: rbac.Grant{Role: rbac.Admin}, ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, id("old"), rbac.Session{Name: "x", Grant: rbac.Grant{Role: rbac.Viewer}, ExpiresAt: now.Add(-time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, id("a"), now)
	if err != nil || got.Name != "ann" || got.TokenID != tid || got.Grant.Fleets[0] != "lab" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if got, err := s.Get(ctx, id("dev"), now); err != nil || got.TokenID != "" || got.Grant.Role != rbac.Admin {
		t.Fatalf("dev session = %+v, %v", got, err)
	}
	if _, err := s.Get(ctx, id("old"), now); !errors.Is(err, rbac.ErrSessionNotFound) {
		t.Errorf("expired session: %v", err)
	}
	// Revoking the token ends its sessions at once.
	if err := tokens.Revoke(ctx, tid, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, id("a"), now); !errors.Is(err, rbac.ErrSessionNotFound) {
		t.Errorf("session of a revoked token: %v", err)
	}
	if n, err := s.Sweep(ctx, now); err != nil || n != 1 {
		t.Errorf("Sweep = %d, %v", n, err)
	}
	if err := s.Delete(ctx, id("dev")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, id("dev"), now); !errors.Is(err, rbac.ErrSessionNotFound) {
		t.Errorf("deleted session: %v", err)
	}
}
