package natstest

import (
	"strings"
	"testing"
)

func TestNamespaceWithoutNATS(t *testing.T) {
	t.Parallel()
	a, b := Namespace(t, "", "it"), Namespace(t, "", "it")
	if !strings.HasPrefix(a, "it") || len(a) != len("it")+8 || a == b {
		t.Fatalf("namespaces %q and %q", a, b)
	}
}

func TestDropUnreachable(t *testing.T) {
	t.Parallel()
	if err := Drop(t.Context(), "nats://127.0.0.1:1", "x"); err == nil {
		t.Fatal("no error for an unreachable server")
	}
}
