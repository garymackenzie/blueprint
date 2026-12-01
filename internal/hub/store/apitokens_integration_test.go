//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

func TestAPITokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &APITokens{Pool: migratedRegistrations(t).Pool}
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, id, hash, err := rbac.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	tok := rbac.Token{
		ID: id, Name: "edge viewer", Grant: rbac.Grant{Role: rbac.Viewer, Fleets: []string{"edge"}}, SecretHash: hash,
		CreatedBy: "test", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err = s.Create(ctx, tok); err != nil {
		t.Fatal(err)
	}
	_, id2, hash2, _ := rbac.NewToken()
	if err = s.Create(ctx, rbac.Token{ID: id2, Name: "admin", Grant: rbac.Grant{Role: rbac.Admin}, SecretHash: hash2, CreatedBy: "test", CreatedAt: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, id)
	if err != nil || got.Name != "edge viewer" || got.Grant.Role != rbac.Viewer || len(got.Grant.Fleets) != 1 || !got.ExpiresAt.Equal(tok.ExpiresAt) || !got.LastUsedAt.IsZero() {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if a, _ := s.Get(ctx, id2); !a.Grant.AllFleets() || !a.ExpiresAt.IsZero() {
		t.Errorf("all-fleets token = %+v", a)
	}
	if _, err = s.Get(ctx, "0000000000000000"); !errors.Is(err, rbac.ErrTokenNotFound) {
		t.Errorf("missing token: %v", err)
	}
	// Touch writes at most once a minute.
	if err = s.Touch(ctx, id, now); err != nil {
		t.Fatal(err)
	}
	if err = s.Touch(ctx, id, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, id); !got.LastUsedAt.Equal(now) {
		t.Errorf("last used = %v, want %v (second touch within a minute ignored)", got.LastUsedAt, now)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) < 2 {
		t.Fatalf("List = %d, %v", len(list), err)
	}
	if err := s.Revoke(ctx, id, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, id, now); !errors.Is(err, rbac.ErrTokenNotFound) {
		t.Errorf("second revoke: %v", err)
	}
	if got, _ := s.Get(ctx, id); got.Usable(now) {
		t.Error("revoked token usable")
	}
}
