package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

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
