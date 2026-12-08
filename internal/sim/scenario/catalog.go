package scenario

import (
	"embed"
	"io/fs"
	"sync"
)

//go:embed catalog/*.yaml
var catalogFS embed.FS

// builtin is the embedded catalogue, loaded once.
var builtin = sync.OnceValues(func() (*Catalog, error) {
	sub, err := fs.Sub(catalogFS, "catalog")
	if err != nil {
		return nil, err
	}
	return Load(sub)
})

// Builtin is the catalogue in internal/sim/scenario/catalog, embedded in
// the binary. Callers must not modify it.
func Builtin() (*Catalog, error) { return builtin() }
