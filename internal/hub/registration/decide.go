package registration

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// ErrInvalidFacts is returned for unusable hardware facts.
var ErrInvalidFacts = errors.New("invalid hardware facts")

// Facts are what a registering machine reports about itself. They are untrusted
// input (CLAUDE.md invariant 7): normalised, length-limited and used only for
// matching and display.
type Facts struct {
	Serial       string
	Manufacturer string
	Model        string
	Hostname     string
	MACs         []string
	// TPMEndorsementKey is the base64 TPM EK public key, if the machine has a TPM.
	// Recorded now; verified by attestation in P9.
	TPMEndorsementKey string
	// Cluster is the cluster name a cluster agent asks for (cluster mode only).
	Cluster string
}

const (
	maxSerial = 64
	maxText   = 128
	maxHost   = 253
	maxMACs   = 16
	maxEK     = 4096
)

// Normalize trims and canonicalises facts and rejects unusable ones. MACs
// become lower-case colon form, de-duplicated and sorted; the serial is
// upper-cased. A node agent must report a serial or at least one MAC.
func (f Facts) Normalize(mode agentv1.AgentMode) (Facts, error) {
	out := Facts{
		Serial:            strings.ToUpper(strings.TrimSpace(f.Serial)),
		Manufacturer:      strings.TrimSpace(f.Manufacturer),
		Model:             strings.TrimSpace(f.Model),
		Hostname:          strings.ToLower(strings.TrimSpace(f.Hostname)),
		TPMEndorsementKey: strings.TrimSpace(f.TPMEndorsementKey),
		Cluster:           strings.TrimSpace(f.Cluster),
	}
	switch {
	case len(out.Serial) > maxSerial, len(out.Manufacturer) > maxText, len(out.Model) > maxText,
		len(out.Hostname) > maxHost, len(out.TPMEndorsementKey) > maxEK, len(f.MACs) > maxMACs:
		return Facts{}, fmt.Errorf("%w: a field is too long", ErrInvalidFacts)
	}
	seen := map[string]bool{}
	for _, m := range f.MACs {
		hw, err := net.ParseMAC(strings.TrimSpace(m))
		if err != nil || len(hw) != 6 {
			return Facts{}, fmt.Errorf("%w: bad MAC address %q", ErrInvalidFacts, m)
		}
		s := hw.String()
		if !seen[s] {
			seen[s] = true
			out.MACs = append(out.MACs, s)
		}
	}
	sort.Strings(out.MACs)
	switch mode {
	case agentv1.AgentMode_AGENT_MODE_NODE:
		if out.Serial == "" && len(out.MACs) == 0 {
			return Facts{}, fmt.Errorf("%w: a node must report a serial number or MAC address", ErrInvalidFacts)
		}
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		if !labelRE.MatchString(out.Cluster) {
			return Facts{}, fmt.Errorf("%w: cluster agent must request a valid cluster name", ErrInvalidFacts)
		}
	default:
		return Facts{}, fmt.Errorf("%w: unknown agent mode", ErrInvalidFacts)
	}
	return out, nil
}

var (
	labelRE   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	notLabel  = regexp.MustCompile(`[^a-z0-9-]+`)
	dashRunRE = regexp.MustCompile(`-{2,}`)
)

// toLabel turns arbitrary text into a DNS-1123 label, or "" if nothing usable remains.
func toLabel(s string) string {
	s = notLabel.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(dashRunRE.ReplaceAllString(s, "-"), "-")
	if len(s) > 63 {
		s = strings.Trim(s[:63], "-")
	}
	return s
}

// NodeName proposes a node name from facts: the short hostname if it's a usable
// label and not a generic default, else "n-<serial>", else "n-<first MAC>".
func NodeName(f Facts) string {
	short, _, _ := strings.Cut(f.Hostname, ".")
	switch short {
	case "", "localhost", "linux", "raspberrypi":
	default:
		if n := toLabel(short); n != "" {
			return n
		}
	}
	if s := toLabel(f.Serial); s != "" {
		return toLabel("n-" + s)
	}
	if len(f.MACs) > 0 {
		return "n-" + strings.ReplaceAll(f.MACs[0], ":", "")
	}
	return ""
}

// InventoryEntry maps hardware to an identity, from an admin-imported manifest.
type InventoryEntry struct {
	Serial    string // upper-case
	MAC       string // lower-case colon form
	SiteGroup string
	Fleet     string
	Site      string
	Cluster   string
	Node      string
}

// IdentityKey is a stable string form of an identity, for comparisons and map
// keys (proto text output is deliberately unstable).
func IdentityKey(id *agentv1.Identity) string {
	return id.GetFleet() + "/" + id.GetSite() + "/" + id.GetCluster() + "/" + id.GetNode()
}

// HoldTakenIdentity turns an approval into a pending decision because the
// identity is already assigned to a different key. The store calls it after
// checking, under lock, that the identity is free.
func HoldTakenIdentity(d Decision) Decision {
	return Decision{Identity: d.Identity, Reason: "identity " + IdentityKey(d.Identity) + " is already assigned to another machine: choose a different identity or retire the old machine"}
}

func (e InventoryEntry) identity() *agentv1.Identity {
	return &agentv1.Identity{Fleet: e.Fleet, Site: e.Site, Cluster: e.Cluster, Node: e.Node}
}

// Inputs are everything Decide needs. The store supplies Candidates (inventory
// entries whose serial or MAC matches the facts) and Conflict (the hardware is
// already bound to a different key).
type Inputs struct {
	Mode       agentv1.AgentMode
	Token      Token
	Facts      Facts // normalised
	Candidates []InventoryEntry
	Conflict   bool
	// Lab enables auto-approval of everything not otherwise decided (ADR-0008).
	Lab bool
}

// Decision is the outcome of a registration.
type Decision struct {
	Approved bool
	// Identity is set when approved. When pending, it may hold a suggestion
	// (e.g. the token's pinned site) to pre-fill the approval UI.
	Identity *agentv1.Identity
	Reason   string
}

// Decide applies the ADR-0008 policy, in order:
//  1. hardware already bound to another key → pending (never auto-approved);
//  2. exactly one inventory identity in the token's scope → approved;
//  3. several conflicting inventory identities → pending;
//  4. lab mode → approved with a generated identity;
//  5. otherwise → pending in the approval queue.
func Decide(in Inputs) Decision {
	suggest := &agentv1.Identity{Fleet: in.Token.Fleet, Site: in.Token.Site}
	if in.Mode == agentv1.AgentMode_AGENT_MODE_NODE {
		suggest.Node = NodeName(in.Facts)
	} else {
		suggest.Cluster = in.Facts.Cluster
	}
	if in.Conflict {
		return Decision{Identity: suggest, Reason: "hardware is already registered with a different key: check for a cloned or replaced machine"}
	}

	if in.Mode == agentv1.AgentMode_AGENT_MODE_NODE {
		matches := map[string]InventoryEntry{}
		for _, c := range in.Candidates {
			if !inScope(c, in.Token) {
				continue
			}
			matches[IdentityKey(c.identity())] = c
		}
		switch len(matches) {
		case 1:
			for _, c := range matches {
				id := c.identity()
				if err := protocol.ValidateIdentity(id, in.Mode); err != nil {
					return Decision{Identity: suggest, Reason: "inventory entry is not a valid identity: " + err.Error()}
				}
				return Decision{Approved: true, Identity: id, Reason: "matched inventory"}
			}
		case 0:
		default:
			return Decision{Identity: suggest, Reason: "hardware matches several inventory entries"}
		}
	}

	if in.Lab {
		id := &agentv1.Identity{Fleet: in.Token.Fleet, Site: in.Token.Site, Cluster: suggest.GetCluster(), Node: suggest.GetNode()}
		if id.GetSite() == "" {
			id.Site = "lab"
		}
		if err := protocol.ValidateIdentity(id, in.Mode); err != nil {
			return Decision{Identity: suggest, Reason: "lab auto-approval could not build a valid identity: " + err.Error()}
		}
		return Decision{Approved: true, Identity: id, Reason: "lab mode auto-approval"}
	}
	return Decision{Identity: suggest, Reason: "awaiting approval"}
}

func inScope(e InventoryEntry, t Token) bool {
	if e.Fleet != t.Fleet {
		return false
	}
	if t.Site != "" && e.Site != t.Site {
		return false
	}
	if t.SiteGroup != "" && e.SiteGroup != t.SiteGroup {
		return false
	}
	return true
}
