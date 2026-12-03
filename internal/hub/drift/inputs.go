package drift

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// AgentVersion is what of an agent's observed state goes into the input
// digest: which state it has reported, and whether it is synced and heard
// from (ADR-0026).
type AgentVersion struct {
	ID string
	// Generation and StateHash are its last applied snapshot or delta;
	// zero and "" before its first complete snapshot.
	Generation int64
	StateHash  string
	Synced     bool
	Stale      bool
}

// Probe is the cheap part of a target's input, enough to decide whether
// it needs comparing again: its render without the body, and its agents'
// versions.
type Probe struct {
	Render render.Stored // without Body
	Agents []AgentVersion
	// ObservedSince is when the hub first stored a change from one of the
	// target's agents after the time asked about; zero if none. With
	// Render.ChangedAt it gives the detection latency.
	ObservedSince time.Time
}

// Loaded is a target's full input, read in one database snapshot: its
// render with the body, its observed state, and the agents' versions the
// view was read at.
type Loaded struct {
	Render render.Stored
	View   invariants.View
	Agents []AgentVersion
}

// InputDigest is the hex SHA-256 of what a report is computed from: both
// engines' versions, the render's status and digest, and each agent's
// version. An unchanged input digest means an unchanged report, so the
// comparison is skipped (ADR-0024). agents is sorted in place by ID.
func InputDigest(rendered render.Stored, agents []AgentVersion) string {
	slices.SortFunc(agents, func(a, b AgentVersion) int { return cmp.Compare(a.ID, b.ID) })
	h := sha256.New()
	var n [8]byte
	num := func(v int64) {
		binary.BigEndian.PutUint64(n[:], uint64(v)) //nolint:gosec // a bit pattern, not arithmetic
		h.Write(n[:])
	}
	str := func(s string) {
		num(int64(len(s)))
		h.Write([]byte(s))
	}
	flag := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	num(EngineVersion)
	num(invariants.EngineVersion)
	str(string(rendered.Status))
	str(rendered.Digest)
	num(int64(len(agents)))
	for _, a := range agents {
		str(a.ID)
		num(a.Generation)
		str(a.StateHash)
		flag(a.Synced)
		flag(a.Stale)
	}
	return hex.EncodeToString(h.Sum(nil))
}
