package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

func TestDesiredHeads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := desiredstore.HeadChanged{Fleet: "retail", Revision: 7, Parent: 6, Digest: "sha256:ab"}

	desiredHeads{}.HeadChanged(ctx, e) // without NATS: nothing to do

	var fleet, payload string
	desiredHeads{publish: func(f string, p []byte) error { fleet, payload = f, string(p); return nil }}.HeadChanged(ctx, e)
	if fleet != "retail" || payload != `{"fleet":"retail","revision":7,"parent":6,"digest":"sha256:ab"}` {
		t.Errorf("published %q %s", fleet, payload)
	}

	var logs bytes.Buffer
	failing := desiredHeads{publish: func(string, []byte) error { return errors.New("nats down") }, log: slog.New(slog.NewTextHandler(&logs, nil))}
	failing.HeadChanged(ctx, e) // logged: consumers also read the head themselves
	if !strings.Contains(logs.String(), "nats down") || !strings.Contains(logs.String(), "revision=7") {
		t.Errorf("log = %s", logs.String())
	}
	if newDesired(nil, nil, slog.New(slog.DiscardHandler)).Events.(desiredHeads).publish != nil {
		t.Error("a publisher without NATS")
	}
}

func TestNewGitSync(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	if r, err := newGitSync("", nil, nil, prometheus.NewRegistry(), log); r != nil || err != nil {
		t.Fatalf("off: %v %v", r, err)
	}
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "git.yaml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := newGitSync(write("fleets: [{fleet: retail, url: 'https://u:p@git.example/r.git', direction: export}]\n"), nil, nil, prometheus.NewRegistry(), log); err == nil {
		t.Error("credentials in the URL were accepted")
	}
	if _, err := newGitSync(write("fleets: [{fleet: retail, url: https://git.example/r.git, direction: export, signingKeyFile: /nonexistent}]\n"), nil, nil, prometheus.NewRegistry(), log); err == nil {
		t.Error("a missing signing key was accepted")
	}
	r, err := newGitSync(write("fleets: [{fleet: retail, url: https://git.example/r.git, direction: export}]\n"), nil, nil, prometheus.NewRegistry(), log)
	if err != nil || r.Syncer("retail") == nil {
		t.Fatalf("on: %v %v", r, err)
	}
}
