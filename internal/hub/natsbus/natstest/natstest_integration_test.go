//go:build integration

package natstest

import (
	"context"
	"os"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

func TestDropRemovesOnlyTheNamespace(t *testing.T) {
	url := os.Getenv("BP_TEST_NATS_URL")
	if url == "" {
		t.Skip("BP_TEST_NATS_URL not set")
	}
	ctx := context.Background()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ns := Namespace(t, "", "drop")
	other := Namespace(t, url, "keep")
	for _, s := range []struct{ name, subject string }{
		{"STATE-" + ns, "drop." + ns + ".>"},
		{"STATE-" + other, "keep." + other + ".>"},
	} {
		if _, err = js.CreateStream(ctx, jetstream.StreamConfig{Name: s.name, Subjects: []string{s.subject}, Storage: jetstream.MemoryStorage}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "routes-" + ns, Storage: jetstream.MemoryStorage}); err != nil {
		t.Fatal(err)
	}
	if err = Drop(ctx, url, ns); err != nil {
		t.Fatal(err)
	}
	if _, err = js.Stream(ctx, "STATE-"+ns); err == nil {
		t.Error("stream left behind")
	}
	if _, err = js.KeyValue(ctx, "routes-"+ns); err == nil {
		t.Error("bucket left behind")
	}
	if _, err = js.Stream(ctx, "STATE-"+other); err != nil {
		t.Errorf("another namespace's stream was removed: %v", err)
	}
}
