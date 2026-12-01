package app

import (
	"errors"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

func TestNotFoundMapping(t *testing.T) {
	t.Parallel()
	if !errors.Is(notFound(store.ErrSiteNotFound), server.ErrNotFound) {
		t.Error("store not-found not mapped")
	}
	other := errors.New("db down")
	if !errors.Is(notFound(other), other) || notFound(nil) != nil {
		t.Error("other errors must pass through")
	}
}
