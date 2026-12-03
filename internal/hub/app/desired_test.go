package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/gitsync"
	"github.com/garymackenzie/blueprint/internal/hub/server"
)

func TestDesiredHeads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := desiredstore.HeadChanged{Fleet: "retail", Revision: 7, Parent: 6, Digest: "sha256:ab"}

	desiredHeads{}.HeadChanged(ctx, e) // no NATS, no listener: nothing to do

	var locals []string
	local := func(_ context.Context, fleet string) { locals = append(locals, fleet) }
	desiredHeads{local: local}.HeadChanged(ctx, e) // without NATS: this replica only

	var fleet, payload string
	desiredHeads{publish: func(f string, p []byte) error { fleet, payload = f, string(p); return nil }, local: local}.HeadChanged(ctx, e)
	if fleet != "retail" || payload != `{"fleet":"retail","revision":7,"parent":6,"digest":"sha256:ab"}` {
		t.Errorf("published %q %s", fleet, payload)
	}

	var logs bytes.Buffer
	failing := desiredHeads{publish: func(string, []byte) error { return errors.New("nats down") }, local: local, log: slog.New(slog.NewTextHandler(&logs, nil))}
	failing.HeadChanged(ctx, e) // logged, and this replica still renders
	if !strings.Contains(logs.String(), "nats down") || !strings.Contains(logs.String(), "revision=7") {
		t.Errorf("log = %s", logs.String())
	}
	if len(locals) != 2 || locals[0] != "retail" || locals[1] != "retail" {
		t.Errorf("told this replica about %v, want retail without NATS and when publishing fails", locals)
	}
	log := slog.New(slog.DiscardHandler)
	if newDesired(nil, nil, newRenderTriggers(log), log).Events.(desiredHeads).publish != nil {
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

// gitStates is an in-memory gitsync.States and Locker.
type gitStates struct{ st desiredstore.GitSync }

func (g *gitStates) Get(context.Context, string) (desiredstore.GitSync, error) { return g.st, nil }

func (g *gitStates) Put(_ context.Context, st desiredstore.GitSync) error { g.st = st; return nil }

func (g *gitStates) Lock(context.Context, string) (func(), bool, error) { return func() {}, true, nil }

func TestGitAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := gitsync.FleetConfig{Fleet: "retail", URL: "https://git.example/r.git", Branch: "main", Path: "fleets/retail", Direction: gitsync.Both, Interval: time.Minute}
	remote, err := gitsync.NewGoGit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	states := &gitStates{st: desiredstore.GitSync{Fleet: "retail", State: desiredstore.SyncOK}}
	api := gitAPI{runner: gitsync.NewRunner(states, nil, &gitsync.Syncer{Cfg: cfg, Remote: remote, States: states}), states: states}
	v, err := api.Status(ctx, "retail")
	if err != nil || v.URL != cfg.URL || v.Path != "fleets/retail" || v.Interval != "1m0s" || v.State.State != "ok" {
		t.Fatalf("status %+v %v", v, err)
	}
	if _, err = api.Status(ctx, "lab"); !errors.Is(err, server.ErrNotConfigured) {
		t.Errorf("unknown fleet: %v", err)
	}
	if _, err = api.Resolve(ctx, "lab", "git", desiredstore.Author{Name: "root"}); !errors.Is(err, server.ErrNotConfigured) {
		t.Errorf("resolve unknown fleet: %v", err)
	}
	if _, err = api.Resolve(ctx, "retail", "git", desiredstore.Author{Name: "root"}); !errors.Is(err, server.ErrNotConflict) {
		t.Errorf("resolve without a conflict: %v", err)
	}
	if err = api.Webhook("lab", nil, nil); !errors.Is(err, server.ErrNotConfigured) {
		t.Errorf("webhook, unknown fleet: %v", err)
	}
	hook := filepath.Join(t.TempDir(), "hook")
	if err = os.WriteFile(hook, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Fleet, cfg.WebhookSecretFile = "lab", hook
	api.runner = gitsync.NewRunner(states, nil, &gitsync.Syncer{Cfg: cfg, Remote: remote, States: states})
	if err = api.Webhook("lab", http.Header{"X-Gitlab-Token": {"x"}}, nil); !errors.Is(err, server.ErrBadSignature) {
		t.Errorf("webhook, bad token: %v", err)
	}
	if err = api.Webhook("lab", http.Header{"X-Gitlab-Token": {"s"}}, nil); err != nil {
		t.Errorf("webhook: %v", err)
	}
}
