// Package drift is the seeded drift scenario suite (#37, ADR-0028). It runs
// the catalogue in internal/sim/scenario against the dev fleet's baseline
// desired state (examples/desired/dev-fleet):
//
//   - offline (no build tag, part of make test): the baseline rendered per
//     simulated site and compared with what the simulator reports, through
//     the pure drift engine;
//   - hub (integration tag, Postgres and NATS): a real in-process hub, a
//     clean simulated fleet over real tunnels, every scenario injected at
//     once and reverted.
//
// Both check that a clean fleet reports nothing but the expected unknowns,
// that each scenario gives exactly its entries on every site it is put on,
// the same on same-profile sites, and that reverting it gives the clean
// report back, byte for byte.
package drift

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/sim/scenario"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// The suite's fleet: big enough that every scenario gets its own two sites
// (TestCatalogFitsTheFleet).
const (
	Fleet = "dev"
	Sites = 48
	Seed  = 1
)

// BaselineDir is the dev fleet's desired state, from this package.
const BaselineDir = "../../examples/desired/dev-fleet"

// NewFleet is the suite's clean simulated fleet.
func NewFleet() *sim.Fleet {
	return sim.NewFleetWith(Fleet, Sites, Seed, sim.FleetOptions{Clean: true})
}

// Baseline reads the dev fleet's desired-state files, in name order.
func Baseline(dir string) ([]desired.SourceFile, error) {
	var files []desired.SourceFile
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // a fixed directory of the repository
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, desired.SourceFile{Path: filepath.ToSlash(rel), Data: data})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the baseline: %w", err)
	}
	slices.SortFunc(files, func(a, b desired.SourceFile) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

// TargetOf is a simulated site as the scenario runner sees it.
func TargetOf(s *sim.Site) scenario.Target {
	return scenario.Target{Fleet: s.Fleet, Site: s.Name, Cluster: s.Cluster, Labels: s.Labels(), Nodes: s.NodeNames}
}
