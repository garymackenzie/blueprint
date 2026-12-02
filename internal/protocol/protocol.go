// Package protocol holds the rules for the agent⇄hub wire protocol that the
// generated protobuf types can't express on their own: protocol negotiation,
// identity validation and basic frame checks. Agent and hub both use it.
package protocol

import (
	"errors"
	"fmt"
	"regexp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// ID is the current protocol identifier. It is negotiated in Hello/HelloAck and
// used as the WebSocket subprotocol name for the tunnel.
const ID = "blueprint.agent.v1alpha1"

// Supported lists the protocol IDs this build speaks, most preferred first.
func Supported() []string { return []string{ID} }

// RelayID is the site relay protocol identifier (ADR-0019): negotiated in
// RelayHello/RelayHelloAck and used as the relay tunnel's WebSocket
// subprotocol.
const RelayID = "blueprint.relay.v1alpha1"

// RelaySupported lists the relay protocol IDs this build speaks.
func RelaySupported() []string { return []string{RelayID} }

// Sentinel errors. Callers match them with errors.Is.
var (
	ErrNoCommonProtocol = errors.New("no common protocol version")
	ErrInvalidIdentity  = errors.New("invalid identity")
	ErrInvalidFrame     = errors.New("invalid frame")
)

// Identity segments must be DNS-1123 labels so they are safe as NATS subject
// tokens, Postgres partition keys and SPIFFE path segments.
var labelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Negotiate picks the protocol to use. The hub's preference order wins: it
// returns the first entry of hubSupported that the agent also offered.
func Negotiate(agentOffered, hubSupported []string) (string, error) {
	offered := make(map[string]struct{}, len(agentOffered))
	for _, p := range agentOffered {
		offered[p] = struct{}{}
	}
	for _, p := range hubSupported {
		if _, ok := offered[p]; ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: agent offered %v, hub supports %v", ErrNoCommonProtocol, agentOffered, hubSupported)
}

// ValidateIdentity checks that id is well formed for an agent running in mode.
// Fleet and site are always required. A cluster agent needs a cluster and no
// node; a node agent needs a node, and may have no cluster yet (day-0 bootstrap).
func ValidateIdentity(id *agentv1.Identity, mode agentv1.AgentMode) error {
	if id == nil {
		return fmt.Errorf("%w: missing", ErrInvalidIdentity)
	}
	if err := checkLabel("fleet", id.GetFleet(), true); err != nil {
		return err
	}
	if err := checkLabel("site", id.GetSite(), true); err != nil {
		return err
	}

	switch mode {
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		if err := checkLabel("cluster", id.GetCluster(), true); err != nil {
			return err
		}
		if id.GetNode() != "" {
			return fmt.Errorf("%w: cluster agent must not set node", ErrInvalidIdentity)
		}
	case agentv1.AgentMode_AGENT_MODE_NODE:
		if err := checkLabel("cluster", id.GetCluster(), false); err != nil {
			return err
		}
		if err := checkLabel("node", id.GetNode(), true); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown agent mode %v", ErrInvalidIdentity, mode)
	}
	return nil
}

// ValidateFrame checks the envelope rules every frame must follow. It does not
// validate the contents of each message type beyond Hello, whose rules decide
// whether a session can start at all.
func ValidateFrame(f *agentv1.Frame) error {
	if f == nil {
		return fmt.Errorf("%w: nil frame", ErrInvalidFrame)
	}
	if f.GetSeq() == 0 {
		return fmt.Errorf("%w: seq must start at 1", ErrInvalidFrame)
	}
	if f.GetOrigin() == nil {
		return fmt.Errorf("%w: missing origin", ErrInvalidFrame)
	}
	if f.GetBody() == nil {
		return fmt.Errorf("%w: missing body", ErrInvalidFrame)
	}
	if h := f.GetHello(); h != nil {
		if len(h.GetProtocolVersions()) == 0 {
			return fmt.Errorf("%w: hello offers no protocol versions", ErrInvalidFrame)
		}
		if err := ValidateIdentity(f.GetOrigin(), h.GetMode()); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidFrame, err)
		}
	}
	return nil
}

func checkLabel(field, v string, required bool) error {
	if v == "" {
		if required {
			return fmt.Errorf("%w: %s is required", ErrInvalidIdentity, field)
		}
		return nil
	}
	if !labelRE.MatchString(v) {
		return fmt.Errorf("%w: %s %q is not a DNS-1123 label", ErrInvalidIdentity, field, v)
	}
	return nil
}
