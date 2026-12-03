package invariants

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/vercmp"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// osReleaseBody is the OSRelease summary "os".
type osReleaseBody struct {
	Release struct {
		ID        string `json:"id"`
		VersionID string `json:"versionId"`
	} `json:"release"`
	Rollback *struct {
		Possible bool   `json:"possible"`
		Reason   string `json:"reason"`
	} `json:"rollback"`
}

type kernelParams struct {
	MinVersion string            `json:"minVersion"`
	ByOS       map[string]string `json:"byOS"`
}

// check checks merged kernel params: some minimum, and no empty one.
func (p kernelParams) check() error {
	if p.MinVersion == "" && len(p.ByOS) == 0 {
		return errors.New("set minVersion or byOS")
	}
	ids := make([]string, 0, len(p.ByOS))
	for id := range p.ByOS {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if p.ByOS[id] == "" {
			return fmt.Errorf("byOS[%s]: want a version", id)
		}
	}
	return nil
}

// minimum is node a's minimum kernel and how to show it: byOS for its OS
// release, else minVersion. It reports false when there is none or the
// OS release is needed and missing (recorded in o).
func (p kernelParams) minimum(releases nodeKind, a Agent, o *Outcome) (version, expected string, ok bool) {
	if len(p.ByOS) == 0 {
		return p.MinVersion, ">= " + p.MinVersion, true
	}
	r, obj, ok := one[osReleaseBody](releases, a, o)
	if !ok {
		return "", "", false
	}
	if m, found := p.ByOS[r.Release.ID]; found {
		return m, fmt.Sprintf(">= %s (%s)", m, r.Release.ID), true
	}
	if p.MinVersion == "" {
		o.Unknown(noteOn(obj, fmt.Sprintf("no minimum kernel for OS %q", r.Release.ID)))
		return "", "", false
	}
	return p.MinVersion, ">= " + p.MinVersion, true
}

func kernelMinVersion() Rule {
	type kernelBody struct {
		Release string `json:"release"`
	}
	return builtin[kernelParams]{
		info:     Info{ID: "kernel-min-version", Description: "Every node's kernel is at least the minimum for its OS (byOS), or the fleet-wide minimum.", Layer: desired.LayerOS, Mode: ModeNode, Severity: SeverityHigh},
		required: kernelParams.check,
		eval: func(v View, p kernelParams) Outcome {
			kernels, releases := indexKind(v, "Kernel"), indexKind(v, "OSRelease")
			return eachNode(v, func(a Agent, o *Outcome) {
				k, kObj, ok := one[kernelBody](kernels, a, o)
				if !ok {
					return
				}
				if k.Release == "" {
					o.Unknown(noteOn(kObj, "kernel release not reported"))
					return
				}
				minimum, expected, ok := p.minimum(releases, a, o)
				if !ok {
					return
				}
				o.Check()
				if vercmp.RPM(k.Release, minimum) < 0 {
					o.Fail(nodeEvidence(kObj, "release", k.Release, expected))
				}
			})
		},
	}
}

type releaseParams struct {
	Allowed []string `json:"allowed"`
}

func osReleaseAllowed() Rule {
	return builtin[releaseParams]{
		info: Info{ID: "os-release-allowed", Description: `Every node runs an allowed OS release: "ID" (any version) or "ID VERSION".`, Layer: desired.LayerOS, Mode: ModeNode, Severity: SeverityHigh},
		required: func(p releaseParams) error {
			if len(p.Allowed) == 0 {
				return errors.New("allowed: want at least one release")
			}
			for _, e := range p.Allowed {
				if n := len(strings.Fields(e)); n < 1 || n > 2 {
					return fmt.Errorf(`allowed: %q: want "ID" or "ID VERSION"`, e)
				}
			}
			return nil
		},
		eval: func(v View, p releaseParams) Outcome {
			releases := indexKind(v, "OSRelease")
			expected := "one of " + strings.Join(p.Allowed, ", ")
			return eachNode(v, func(a Agent, o *Outcome) {
				r, obj, ok := one[osReleaseBody](releases, a, o)
				if !ok {
					return
				}
				if r.Release.ID == "" {
					o.Unknown(noteOn(obj, "OS release not reported"))
					return
				}
				o.Check()
				allowed := slices.ContainsFunc(p.Allowed, func(e string) bool {
					f := strings.Fields(e)
					return f[0] == r.Release.ID && (len(f) == 1 || f[1] == r.Release.VersionID)
				})
				if !allowed {
					o.Fail(nodeEvidence(obj, "release", strings.TrimSpace(r.Release.ID+" "+r.Release.VersionID), expected))
				}
			})
		},
	}
}

func osRollbackAvailable() Rule {
	return builtin[noParams]{
		info: Info{ID: "os-rollback-available", Description: "Every node can roll back an OS change (snapshots on a btrfs root).", Layer: desired.LayerOS, Mode: ModeNode, Severity: SeverityMedium},
		eval: func(v View, _ noParams) Outcome {
			releases := indexKind(v, "OSRelease")
			return eachNode(v, func(a Agent, o *Outcome) {
				r, obj, ok := one[osReleaseBody](releases, a, o)
				if !ok {
					return
				}
				if r.Rollback == nil {
					o.Unknown(noteOn(obj, "rollback not reported"))
					return
				}
				o.Check()
				if !r.Rollback.Possible {
					e := nodeEvidence(obj, "rollback.possible", "false", "true")
					e.Note = r.Rollback.Reason
					o.Fail(e)
				}
			})
		},
	}
}
