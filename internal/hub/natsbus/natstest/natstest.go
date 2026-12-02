// Package natstest gives integration tests a NATS namespace of their own on
// a shared NATS server, and removes what they created there when they end.
package natstest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// cleanupTimeout bounds the clean-up at the end of a test.
const cleanupTimeout = 10 * time.Second

// Namespace returns a fresh namespace, prefix plus random hex, for use with
// natsbus.Namespace. When url is set, every JetStream stream whose name
// ends in "-<namespace>" (the hub's state stream, and the key-value buckets,
// stored as streams named KV_<bucket>) is deleted when t ends, so test runs
// don't fill the shared server's JetStream storage.
func Namespace(t testing.TB, url, prefix string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	ns := prefix + hex.EncodeToString(b)
	if url != "" {
		// The test's own context is cancelled before clean-ups run.
		ctx := context.WithoutCancel(t.Context())
		t.Cleanup(func() {
			if err := Drop(ctx, url, ns); err != nil {
				t.Errorf("natstest: cleaning up namespace %s: %v", ns, err)
			}
		})
	}
	return ns
}

// Drop deletes every JetStream stream whose name ends in "-<ns>".
func Drop(ctx context.Context, url, ns string) error {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	nc, err := nats.Connect(url)
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	suffix := "-" + ns
	names := js.StreamNames(ctx)
	var errs []error
	for name := range names.Name() {
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			errs = append(errs, err)
		}
	}
	if err := names.Err(); err != nil && !errors.Is(err, jetstream.ErrEndOfData) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
