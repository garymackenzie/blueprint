// Package pki implements Blueprint's agent identity certificates (ADR-0008):
// SPIFFE IDs, CSRs, a two-tier CA, issuing and verifying agent and hub
// certificates, and PEM encoding. It performs no I/O; callers load and store
// keys and certificates. Shared by hub and agent.
package pki

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// TrustDomain is the SPIFFE trust domain for all Blueprint identities.
const TrustDomain = "blueprint"

// absent marks a missing cluster or node in a SPIFFE path. "_" is never a valid
// DNS-1123 label, so it cannot collide with a real name.
const absent = "_"

// ErrInvalidSPIFFEID is returned for a malformed or foreign SPIFFE ID.
var ErrInvalidSPIFFEID = errors.New("invalid SPIFFE ID")

// SPIFFEID returns spiffe://blueprint/<fleet>/<site>/<cluster>/<node> for id.
// It does not validate the identity against a mode; callers do that with
// protocol.ValidateIdentity.
func SPIFFEID(id *agentv1.Identity) (*url.URL, error) {
	if id == nil || id.GetFleet() == "" || id.GetSite() == "" {
		return nil, fmt.Errorf("%w: fleet and site are required", ErrInvalidSPIFFEID)
	}
	seg := func(s string) string {
		if s == "" {
			return absent
		}
		return s
	}
	return &url.URL{
		Scheme: "spiffe",
		Host:   TrustDomain,
		Path:   "/" + strings.Join([]string{id.GetFleet(), id.GetSite(), seg(id.GetCluster()), seg(id.GetNode())}, "/"),
	}, nil
}

// ParseSPIFFEID converts a Blueprint SPIFFE ID back into an Identity and checks
// every segment is a valid label. The mode is inferred: a node segment means a
// node agent, otherwise a cluster agent.
func ParseSPIFFEID(u *url.URL) (*agentv1.Identity, agentv1.AgentMode, error) {
	unspecified := agentv1.AgentMode_AGENT_MODE_UNSPECIFIED
	if u == nil || u.Scheme != "spiffe" || u.Host != TrustDomain || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, unspecified, fmt.Errorf("%w: %v", ErrInvalidSPIFFEID, u)
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 4 {
		return nil, unspecified, fmt.Errorf("%w: want 4 path segments, got %d", ErrInvalidSPIFFEID, len(parts))
	}
	val := func(s string) string {
		if s == absent {
			return ""
		}
		return s
	}
	id := &agentv1.Identity{Fleet: parts[0], Site: parts[1], Cluster: val(parts[2]), Node: val(parts[3])}
	mode := agentv1.AgentMode_AGENT_MODE_CLUSTER
	if id.GetNode() != "" {
		mode = agentv1.AgentMode_AGENT_MODE_NODE
	}
	if err := protocol.ValidateIdentity(id, mode); err != nil {
		return nil, unspecified, fmt.Errorf("%w: %w", ErrInvalidSPIFFEID, err)
	}
	return id, mode, nil
}
