package invariants

import (
	"slices"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Node rules read what node agents report (ADR-0012, ADR-0017): the
// OSRelease and Kernel summaries, and the firmware layer's FirmwareStatus,
// BIOSSettings and FirmwareComponents.

// nodeAPIVersion is the apiVersion of everything node agents report.
const nodeAPIVersion = "node.blueprint.dev/v1alpha1"

// eachNode calls check for every node agent of the target that has a
// complete snapshot. No node agents at all is unknown.
func eachNode(v View, check func(a Agent, o *Outcome)) Outcome {
	o := Outcome{Empty: "no node agents reported"}
	for _, a := range syncedAgents(v, ModeNode, &o) {
		check(a, &o)
	}
	return o
}

// nodeKind indexes one kind of node object by agent: node agents report
// one object of each summary kind (OSRelease, Kernel, FirmwareStatus...).
type nodeKind struct {
	kind string
	by   map[string][]Object
}

func indexKind(v View, kind string) nodeKind {
	return nodeKind{kind: kind, by: objectsByAgent(v, nodeAPIVersion, kind)}
}

// one decodes agent a's object of this kind. A missing or malformed
// object is recorded as unknown and reported false.
func one[T any](k nodeKind, a Agent, o *Outcome) (T, Object, bool) {
	var zero T
	objs := k.by[a.ID]
	if len(objs) == 0 {
		o.Unknown(Evidence{Agent: a.ID, Kind: k.kind, Note: "no " + k.kind + " reported"})
		return zero, Object{}, false
	}
	t, ok := decode[T](objs[0], o)
	return t, objs[0], ok
}

func nodeEvidence(obj Object, path, actual, expected string) Evidence {
	return Evidence{Agent: obj.Agent, Kind: obj.Kind, Name: obj.Name, Path: path, Actual: actual, Expected: expected}
}

func noteOn(obj Object, note string) Evidence {
	return Evidence{Agent: obj.Agent, Kind: obj.Kind, Name: obj.Name, Note: note}
}

// firmwareStatus is the firmware layer's FirmwareStatus "firmware".
type firmwareStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// notAvailable explains missing firmware data from the layer's status.
func notAvailable(st firmwareStatus, obj Object, otherwise string) Evidence {
	if st.State == "available" {
		return noteOn(obj, otherwise)
	}
	why := st.Reason
	if why == "" {
		why = st.State
	}
	return noteOn(obj, "firmware not available: "+why)
}

type noParams struct{}

func secureBootEnabled() Rule {
	type biosSettings struct {
		SecureBoot *struct {
			Enabled     *bool  `json:"enabled"`
			CurrentBoot string `json:"currentBoot"`
		} `json:"secureBoot"`
	}
	return builtin[noParams]{
		info: Info{ID: "secure-boot-enabled", Description: "BIOS Secure Boot is enabled, and was on for the current boot, on every node.", Layer: desired.LayerFirmware, Mode: ModeNode, Severity: SeverityCritical},
		eval: func(v View, _ noParams) Outcome {
			status, settings := indexKind(v, "FirmwareStatus"), indexKind(v, "BIOSSettings")
			return eachNode(v, func(a Agent, o *Outcome) {
				st, stObj, ok := one[firmwareStatus](status, a, o)
				if !ok {
					return
				}
				if len(settings.by[a.ID]) == 0 {
					o.Unknown(notAvailable(st, stObj, "no BIOSSettings reported"))
					return
				}
				b, obj, ok := one[biosSettings](settings, a, o)
				if !ok {
					return
				}
				if b.SecureBoot == nil || b.SecureBoot.Enabled == nil {
					o.Unknown(noteOn(obj, "Secure Boot state not reported"))
					return
				}
				o.Check()
				if !*b.SecureBoot.Enabled {
					o.Fail(nodeEvidence(obj, "secureBoot.enabled", "false", "true"))
				}
				if b.SecureBoot.CurrentBoot == "Disabled" {
					o.Fail(nodeEvidence(obj, "secureBoot.currentBoot", "Disabled", "Enabled"))
				}
			})
		},
	}
}

type componentParams struct {
	ExceptClasses []string `json:"exceptClasses"`
}

func firmwareComponentsHealthy() Rule {
	return builtin[componentParams]{
		info: Info{ID: "firmware-components-healthy", Description: "Every firmware component that reports its health reports OK.", Layer: desired.LayerFirmware, Mode: ModeNode, Severity: SeverityMedium},
		eval: func(v View, p componentParams) Outcome {
			status, components := indexKind(v, "FirmwareStatus"), indexKind(v, "FirmwareComponent")
			return eachNode(v, func(a Agent, o *Outcome) {
				st, stObj, ok := one[firmwareStatus](status, a, o)
				if !ok {
					return
				}
				objs := components.by[a.ID]
				unhealthy, reported, ok := componentHealth(objs, p.ExceptClasses, o)
				switch {
				case !ok: // a malformed component, already unknown
				case len(objs) == 0:
					o.Unknown(notAvailable(st, stObj, "no FirmwareComponent reported"))
				case reported == 0:
					o.Unknown(Evidence{Agent: a.ID, Kind: "FirmwareComponent", Note: "no component reports its health"})
				default:
					o.Check()
					for _, e := range unhealthy {
						o.Fail(e)
					}
				}
			})
		},
	}
}

// componentHealth checks one node's components outside except: those
// whose health isn't OK, and how many report a health at all. It reports
// false if a component is malformed (recorded in o).
func componentHealth(objs []Object, except []string, o *Outcome) (unhealthy []Evidence, reported int, ok bool) {
	type component struct {
		Class  string `json:"class"`
		Status *struct {
			Health string `json:"health"`
		} `json:"status"`
	}
	ok = true
	for _, obj := range objs {
		c, decoded := decode[component](obj, o)
		if !decoded {
			ok = false
			continue
		}
		if c.Status == nil || c.Status.Health == "" || slices.Contains(except, c.Class) {
			continue
		}
		reported++
		if c.Status.Health != "OK" {
			unhealthy = append(unhealthy, nodeEvidence(obj, "status.health", c.Status.Health, "OK"))
		}
	}
	return unhealthy, reported, ok
}
