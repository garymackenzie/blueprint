// Package fwinv is the node agent's read-only view of its server's firmware
// (ADR-0017): the report the BMC helper produces from Redfish, the
// FirmwareDriver interface that hides HPE and Dell differences, and the
// resources the agent reports in the firmware layer.
//
// It does no I/O of its own: Collect reads through a Getter (the Redfish
// client in production, a mockup server in tests).
package fwinv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// APIVersion is the apiVersion of everything the node agent reports.
const APIVersion = "node.blueprint.dev/v1alpha1"

// ReportVersion is the version of the Report format the helper writes.
const ReportVersion = 1

// States of the firmware layer.
const (
	StateAvailable    = "available"
	StateNotAvailable = "not-available" // a fact about the machine: no BMC, not set up
	StateDegraded     = "degraded"      // the BMC is there but couldn't be read this time
)

// Reasons for a state other than available.
const (
	ReasonNoBMC              = "no-bmc"
	ReasonHelperNotInstalled = "helper-not-installed"
	ReasonDisabled           = "disabled"
	ReasonRelayNotImpl       = "relay-not-implemented"
	ReasonHIDown             = "host-interface-down"
	ReasonHIManagedElsewhere = "host-interface-managed-elsewhere"
	ReasonHIConfigFailed     = "host-interface-config-failed"
	ReasonNoCredentials      = "no-credentials"
	ReasonAuthFailed         = "auth-failed"
	ReasonTLSVerifyFailed    = "tls-verify-failed"
	ReasonBMCError           = "bmc-error"
)

// Access paths to the BMC.
const (
	AccessHostInterface = "host-interface"
	AccessRelay         = "relay"
)

// Component classes.
const (
	ClassBIOS              = "bios"
	ClassBMC               = "bmc"
	ClassNIC               = "nic"
	ClassStorageController = "storage-controller"
	ClassDrive             = "drive"
	ClassCPLD              = "cpld"
	ClassPSU               = "psu"
	ClassOther             = "other"
)

// Power profiles, normalized across vendors.
const (
	PowerPerformance = "performance"
	PowerBalanced    = "balanced"
	PowerSaving      = "power-saving"
	PowerCustom      = "custom"
)

// Report is what the BMC helper hands the agent: no secrets, only what is
// reported.
type Report struct {
	Version    int         `json:"version"`
	Status     Status      `json:"status"`
	Components []Component `json:"components,omitempty"`
	BIOS       *BIOS       `json:"bios,omitempty"`
}

// Status is the FirmwareStatus resource: whether the firmware layer could be
// read, and about what.
type Status struct {
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Access is how the BMC was reached: "host-interface" (or "relay", P6).
	Access string `json:"access,omitempty"`
	Vendor string `json:"vendor,omitempty"`
	Model  string `json:"model,omitempty"`
	Driver string `json:"driver,omitempty"`
	BMC    *BMC   `json:"bmc,omitempty"`
	Link   *Link  `json:"link,omitempty"`
	// Auth is "configured" or "none": never the credential.
	Auth           string `json:"auth,omitempty"`
	ComponentCount int    `json:"componentCount"`
	// Unavailable names sections that couldn't be read, with the reason.
	Unavailable map[string]string `json:"unavailable,omitempty"`
}

// BMC describes the management controller.
type BMC struct {
	Model           string `json:"model,omitempty"`
	FirmwareVersion string `json:"firmwareVersion,omitempty"`
	RedfishVersion  string `json:"redfishVersion,omitempty"`
	Address         string `json:"address,omitempty"`
	// TLSSPKISHA256 fingerprints the BMC certificate's public key, so a
	// changed certificate shows as a change (ADR-0017).
	TLSSPKISHA256 string `json:"tlsSPKISHA256,omitempty"`
}

// Link is the link helper's result for the Host Interface NIC.
type Link struct {
	// State: already-configured, configured, managed-elsewhere, disabled,
	// not-found or failed.
	State     string `json:"state"`
	Interface string `json:"interface,omitempty"`
	Address   string `json:"address,omitempty"`
	Manager   string `json:"manager,omitempty"` // NetworkManager, wicked, systemd-networkd
	Message   string `json:"message,omitempty"`
}

// Component is an installed firmware component (a FirmwareComponent).
type Component struct {
	// Key is the stable resource name: the same component keeps it across
	// updates, so an update is a change, not a delete and an add.
	Key             string   `json:"-"`
	Class           string   `json:"class"`
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	Version         string   `json:"version,omitempty"`
	PreviousVersion string   `json:"previousVersion,omitempty"`
	Manufacturer    string   `json:"manufacturer,omitempty"`
	SoftwareID      string   `json:"softwareId,omitempty"`
	ReleaseDate     string   `json:"releaseDate,omitempty"`
	Updateable      bool     `json:"updateable"`
	Status          *Health  `json:"status,omitempty"`
	RelatedItems    []string `json:"relatedItems,omitempty"`
}

// Health is a Redfish Status.
type Health struct {
	State  string `json:"state,omitempty"`
	Health string `json:"health,omitempty"`
}

// BIOS is the BIOSSettings resource: the settings policy cares about,
// normalized, plus the allowlisted raw attributes.
type BIOS struct {
	BIOSVersion       string         `json:"biosVersion,omitempty"`
	SecureBoot        *SecureBoot    `json:"secureBoot,omitempty"`
	BootMode          string         `json:"bootMode,omitempty"`
	Virtualization    Virtualization `json:"virtualization"`
	PowerProfile      PowerProfile   `json:"powerProfile"`
	PendingChanges    bool           `json:"pendingChanges"`
	PendingAttributes []string       `json:"pendingAttributes,omitempty"`
	Attributes        map[string]any `json:"attributes,omitempty"`
}

// SecureBoot is UEFI Secure Boot.
type SecureBoot struct {
	Enabled     *bool  `json:"enabled,omitempty"`
	CurrentBoot string `json:"currentBoot,omitempty"`
	Mode        string `json:"mode,omitempty"`
}

// Virtualization is CPU virtualisation, IOMMU (VT-d/AMD-Vi) and SR-IOV.
type Virtualization struct {
	CPU   *bool `json:"cpu,omitempty"`
	IOMMU *bool `json:"iommu,omitempty"`
	SRIOV *bool `json:"sriov,omitempty"`
}

// PowerProfile is the BIOS power/performance profile.
type PowerProfile struct {
	Normalized string `json:"normalized,omitempty"`
	Raw        string `json:"raw,omitempty"`
}

// NotAvailable is a report for a machine whose firmware can't be read.
func NotAvailable(state, reason, message string) *Report {
	return &Report{Version: ReportVersion, Status: Status{State: state, Reason: reason, Message: message}}
}

// Resources turns a report into reported resources: FirmwareStatus
// "firmware", one FirmwareComponent per component and BIOSSettings "bios".
// Versions are content hashes, so an unchanged item is no change.
func (r *Report) Resources() ([]*agentv1.Resource, error) {
	st := r.Status
	st.ComponentCount = len(r.Components)
	out := make([]*agentv1.Resource, 0, len(r.Components)+2)
	add := func(kind, name string, body any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding %s %s: %w", kind, name, err)
		}
		sum := sha256.Sum256(raw)
		res := &agentv1.Resource{
			Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_FIRMWARE, ApiVersion: APIVersion, Kind: kind, Name: name},
			ResourceVersion: hex.EncodeToString(sum[:12]), Json: raw,
		}
		if protocol.ValidResourceKey(res.GetKey(), res.GetResourceVersion()) {
			out = append(out, res) // a name the protocol can't carry is skipped, not fatal
		}
		return nil
	}
	if err := add("FirmwareStatus", "firmware", st); err != nil {
		return nil, err
	}
	for _, c := range r.Components {
		if err := add("FirmwareComponent", c.Key, c); err != nil {
			return nil, err
		}
	}
	if r.BIOS != nil {
		if err := add("BIOSSettings", "bios", r.BIOS); err != nil {
			return nil, err
		}
	}
	return out, nil
}
