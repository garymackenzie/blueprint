//go:build integration

package store

import (
	"context"
	"testing"
)

func TestRelayTrust(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &RelayTrust{Pool: migratedRegistrations(t).Pool}
	if trust, err := s.Get(ctx, "retail"); err != nil || trust != TrustBlind {
		t.Fatalf("default = %q %v", trust, err)
	}
	if err := s.Set(ctx, "retail", TrustTrusted, "ana", "tok-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "retail", TrustBlind, "bo", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "lab", TrustTrusted, "ana", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "lab", "sometimes", "ana", ""); err == nil {
		t.Fatal("unknown mode stored")
	}
	if trust, _ := s.Get(ctx, "retail"); trust != TrustBlind {
		t.Fatalf("retail = %q", trust)
	}
	all, err := s.List(ctx, nil)
	if err != nil || len(all) != 2 || all[0].Fleet != "lab" || all[0].Trust != TrustTrusted || all[1].UpdatedBy != "bo" {
		t.Fatalf("list = %+v %v", all, err)
	}
	if some, _ := s.List(ctx, []string{"retail"}); len(some) != 1 || some[0].Fleet != "retail" {
		t.Fatalf("scoped list = %+v", some)
	}
	hist, err := s.History(ctx, "retail", 10)
	if err != nil || len(hist) != 2 || hist[0].Trust != TrustBlind || hist[1].ChangedBy != "ana" || hist[1].TokenID != "tok-1" {
		t.Fatalf("history = %+v %v", hist, err)
	}
}
