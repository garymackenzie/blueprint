//go:build integration

package store

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

func TestDesiredGitSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := migratedPool(t)
	s := &DesiredGitSync{Pool: pool}

	st, err := s.Get(ctx, "retail")
	if err != nil || st.State != desiredstore.SyncOK || st.LastCommit != "" || st.LastRevision != 0 {
		t.Fatalf("never synced: %+v %v", st, err)
	}
	m, err := (&DesiredRevisions{Pool: pool}).Create(ctx, record("retail", 0, desiredFiles("global.yaml", globalDoc)))
	if err != nil {
		t.Fatal(err)
	}
	want := desiredstore.GitSync{
		Fleet: "retail", LastCommit: "abc", LastRevision: m.ID, State: desiredstore.SyncInvalid,
		Detail: desiredstore.GitSyncDetail{FailedCommit: "def", Problems: []desiredstore.SyncProblem{{File: "a.yaml", Line: 2, Msg: "bad"}}},
	}
	for range 2 { // insert, then update
		if err = s.Put(ctx, want); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Get(ctx, "retail")
	if err != nil || got.Updated.IsZero() {
		t.Fatalf("Get = %+v %v", got, err)
	}
	got.Updated = want.Updated
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("state (-want +got):\n%s", diff)
	}

	unlock, ok, err := s.Lock(ctx, "retail")
	if err != nil || !ok {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	if _, ok2, err2 := s.Lock(ctx, "retail"); err2 != nil || ok2 {
		t.Fatalf("second lock: %v %v", ok2, err2)
	}
	if u, okLab, errLab := s.Lock(ctx, "lab"); errLab != nil || !okLab {
		t.Fatalf("another fleet: %v %v", okLab, errLab)
	} else {
		u()
	}
	unlock()
	if u, ok3, err3 := s.Lock(ctx, "retail"); err3 != nil || !ok3 {
		t.Fatalf("after unlock: %v %v", ok3, err3)
	} else {
		u()
	}
}
