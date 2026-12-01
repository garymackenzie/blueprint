package osinv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// APIVersion is the apiVersion of everything the node agent reports.
const APIVersion = "node.blueprint.dev/v1alpha1"

// Resources turns an inventory into reported resources: one per package,
// snapshot, sysctl, unit, managed file, distribution and runtime, plus the
// OSRelease and Kernel summaries. Versions are content hashes, so an
// unchanged item is no change.
func (inv *Inventory) Resources() ([]*agentv1.Resource, error) {
	osl, k8s := agentv1.Layer_LAYER_OS, agentv1.Layer_LAYER_KUBERNETES
	var out []*agentv1.Resource
	add := func(layer agentv1.Layer, kind, name string, body any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding %s %s: %w", kind, name, err)
		}
		sum := sha256.Sum256(raw)
		r := &agentv1.Resource{
			Key:             &agentv1.ResourceKey{Layer: layer, ApiVersion: APIVersion, Kind: kind, Name: name},
			ResourceVersion: hex.EncodeToString(sum[:12]), Json: raw,
		}
		if !protocol.ValidResourceKey(r.GetKey(), r.GetResourceVersion()) {
			return nil // a name the protocol can't carry (not UTF-8, say): skipped, not fatal
		}
		out = append(out, r)
		return nil
	}
	steps := []func() error{
		func() error {
			return add(osl, "OSRelease", "os", map[string]any{
				"driver": inv.Driver, "release": inv.Release, "rollback": inv.Rollback,
				"currentSnapshot": inv.CurrentSnapshot, "pendingReboot": inv.PendingReboot,
				"unavailable": inv.Unavailable, "packageCount": len(inv.Packages),
			})
		},
		func() error { return add(osl, "Kernel", "kernel", inv.Kernel) },
	}
	for _, p := range inv.Packages {
		steps = append(steps, func() error { return add(osl, "Package", p.Name, p) })
	}
	for _, s := range inv.Snapshots {
		steps = append(steps, func() error { return add(osl, "Snapshot", strconv.Itoa(s.Number), s) })
	}
	for _, s := range inv.Sysctls {
		steps = append(steps, func() error { return add(osl, "Sysctl", s.Key, s) })
	}
	for _, u := range inv.Units {
		steps = append(steps, func() error { return add(osl, "SystemdUnit", u.Name, u) })
	}
	for _, f := range inv.ManagedFiles {
		steps = append(steps, func() error { return add(osl, "ManagedFile", f.Path, f) })
	}
	for _, d := range inv.Kubernetes {
		steps = append(steps, func() error { return add(k8s, "KubernetesDistribution", d.Name, d) })
	}
	for _, r := range inv.Runtimes {
		steps = append(steps, func() error { return add(k8s, "ContainerRuntime", r.Name+":"+r.Binary, r) })
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
