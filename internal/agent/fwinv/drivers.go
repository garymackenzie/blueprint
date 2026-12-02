package fwinv

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Member is a Redfish SoftwareInventory member, as decoded.
type Member struct {
	ODataID      string `json:"@odata.id"`
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	Version      string `json:"Version"`
	Manufacturer string `json:"Manufacturer"`
	SoftwareID   string `json:"SoftwareId"`
	ReleaseDate  string `json:"ReleaseDate"`
	Updateable   bool   `json:"Updateable"`
	Status       *struct {
		State  string `json:"State"`
		Health string `json:"Health"`
	} `json:"Status"`
	RelatedItem []struct {
		ODataID string `json:"@odata.id"`
	} `json:"RelatedItem"`
	Oem struct {
		Hpe *struct {
			DeviceContext string `json:"DeviceContext"`
		} `json:"Hpe"`
	} `json:"Oem"`
}

// Roles a member plays in the inventory.
const (
	RoleInstalled = "installed"
	RolePrevious  = "previous" // the version a rollback would restore (Dell)
	RoleSkip      = "skip"     // staged or available, not installed
)

// FirmwareDriver hides one vendor's Redfish differences (PLAN §3.1). P6 adds
// the update methods.
type FirmwareDriver interface {
	// Name is the driver: "hpe", "dell" or "generic".
	Name() string
	// Attributes are the BIOS attributes reported; everything else is
	// dropped as soon as it is decoded (some hold secrets).
	Attributes() []string
	// Component normalizes an inventory member and says what it is.
	Component(m Member) (Component, string)
	// Normalize fills b's normalized settings from b.Attributes.
	Normalize(b *BIOS)
}

// DriverFor picks the driver for a service root's Vendor and Oem keys.
func DriverFor(vendor string, oem map[string]json.RawMessage) FirmwareDriver {
	v := strings.ToLower(vendor)
	_, hpe := oem["Hpe"]
	_, hp := oem["Hp"]
	_, dell := oem["Dell"]
	switch {
	case hpe || hp || strings.Contains(v, "hpe") || strings.Contains(v, "hewlett"):
		return hpeDriver{}
	case dell || strings.Contains(v, "dell"):
		return dellDriver{}
	}
	return genericDriver{}
}

// base is what every driver shares.
func base(m Member, key string) Component {
	c := Component{
		Key: key, ID: m.ID, Name: m.Name, Version: m.Version, Manufacturer: m.Manufacturer,
		SoftwareID: m.SoftwareID, ReleaseDate: m.ReleaseDate, Updateable: m.Updateable,
		Class: classify(m.ID + " " + m.Name),
	}
	if m.Status != nil {
		c.Status = &Health{State: m.Status.State, Health: m.Status.Health}
	}
	for _, r := range m.RelatedItem {
		c.RelatedItems = append(c.RelatedItems, r.ODataID)
	}
	if c.Key == "" {
		c.Key = m.ODataID
	}
	return c
}

// classRules map words in a component's ID or name to its class, first
// match wins (the BMC before "controller": iDRAC's Lifecycle Controller).
var classRules = []struct {
	class string
	words []string
}{
	{ClassBMC, []string{"bmc", "ilo", "idrac", "remote access", "lifecycle controller", "baseboard management"}},
	{ClassBIOS, []string{"bios", "system rom", "uefi"}},
	{ClassCPLD, []string{"cpld", "programmable logic"}},
	{ClassPSU, []string{"psu", "power supply"}},
	{ClassDrive, []string{"disk", "drive", "ssd", "nvme", "hdd"}},
	{ClassStorageController, []string{"raid", "perc", "hba", "storage", "smart array", "mr416", "sas controller", "boss"}},
	{ClassNIC, []string{"nic", "ethernet", "network", "connectx", "lom", "ocp"}},
}

func classify(s string) string {
	s = strings.ToLower(s)
	for _, r := range classRules {
		for _, w := range r.words {
			if strings.Contains(s, w) {
				return r.class
			}
		}
	}
	return ClassOther
}

// enabled reads an "Enabled"/"Disabled" attribute.
func enabled(attrs map[string]any, name string) *bool {
	s, ok := attrs[name].(string)
	if !ok {
		return nil
	}
	switch strings.ToLower(s) {
	case "enabled", "enable", "on", "true":
		return ptr(true)
	case "disabled", "disable", "off", "false":
		return ptr(false)
	}
	return nil
}

func str(attrs map[string]any, name string) string {
	s, _ := attrs[name].(string)
	return s
}

func ptr[T any](v T) *T { return &v }

// profile normalizes a power profile value from a table, "custom" if unknown.
func profile(raw string, table map[string]string) PowerProfile {
	if raw == "" {
		return PowerProfile{}
	}
	n, ok := table[raw]
	if !ok {
		n = PowerCustom
	}
	return PowerProfile{Normalized: n, Raw: raw}
}

// secureBootAttr fills Secure Boot from a BIOS attribute when the
// SecureBoot resource wasn't readable.
func secureBootAttr(b *BIOS, name string) {
	if b.SecureBoot == nil {
		if e := enabled(b.Attributes, name); e != nil {
			b.SecureBoot = &SecureBoot{Enabled: e}
		}
	}
}

// genericDriver follows the DMTF schema and common attribute names.
type genericDriver struct{}

func (genericDriver) Name() string { return "generic" }

func (genericDriver) Attributes() []string {
	return []string{"BootMode", "PowerProfile", "ProcVirtualization", "ProcHyperthreading", "ProcTurboMode", "SecureBoot", "Sriov"}
}

func (genericDriver) Component(m Member) (Component, string) { return base(m, m.ID), RoleInstalled }

var genericProfiles = map[string]string{
	"MaxPerf": PowerPerformance, "Performance": PowerPerformance, "MaxPerformance": PowerPerformance,
	"Balanced": PowerBalanced, "PowerSaving": PowerSaving, "MinPower": PowerSaving,
}

func (genericDriver) Normalize(b *BIOS) {
	b.BootMode = str(b.Attributes, "BootMode")
	b.Virtualization = Virtualization{CPU: enabled(b.Attributes, "ProcVirtualization"), SRIOV: enabled(b.Attributes, "Sriov")}
	b.PowerProfile = profile(str(b.Attributes, "PowerProfile"), genericProfiles)
	secureBootAttr(b, "SecureBoot")
}

// hpeDriver is HPE iLO 5/6 (ProLiant Gen10/11).
type hpeDriver struct{}

func (hpeDriver) Name() string { return "hpe" }

func (hpeDriver) Attributes() []string {
	return []string{
		"BootMode", "SecureBootStatus", "ProcVirtualization", "IntelProcVtd", "ProcAmdIoVt", "Sriov",
		"WorkloadProfile", "PowerRegulator", "ProcHyperthreading",
	}
}

// Component names HPE components by name and device context ("System
// Board", "Slot 3"): their member IDs are indexes that can reorder.
func (hpeDriver) Component(m Member) (Component, string) {
	key := m.Name
	if m.Oem.Hpe != nil && m.Oem.Hpe.DeviceContext != "" {
		key += " @ " + m.Oem.Hpe.DeviceContext
	}
	if m.Name == "" {
		key = m.ID
	}
	return base(m, key), RoleInstalled
}

var (
	hpeWorkloads = map[string]string{
		"GeneralPeakFrequencyCompute": PowerPerformance, "GeneralThroughputCompute": PowerPerformance,
		"Virtualization-MaxPerformance": PowerPerformance, "LowLatency": PowerPerformance,
		"MissionCritical": PowerPerformance, "TransactionalApplicationProcessing": PowerPerformance,
		"HighPerformanceCompute": PowerPerformance, "DecisionSupport": PowerPerformance,
		"GeneralPowerEfficientCompute": PowerBalanced, "Virtualization-PowerEfficient": PowerBalanced,
		"GraphicProcessing": PowerPerformance, "IOThroughput": PowerPerformance,
	}
	hpeRegulator = map[string]string{
		"StaticHighPerf": PowerPerformance, "DynamicPowerSavings": PowerBalanced,
		"OsControl": PowerBalanced, "StaticLowPower": PowerSaving,
	}
)

func (hpeDriver) Normalize(b *BIOS) {
	a := b.Attributes
	b.BootMode = str(a, "BootMode")
	iommu := enabled(a, "IntelProcVtd")
	if iommu == nil {
		iommu = enabled(a, "ProcAmdIoVt")
	}
	b.Virtualization = Virtualization{CPU: enabled(a, "ProcVirtualization"), IOMMU: iommu, SRIOV: enabled(a, "Sriov")}
	w := str(a, "WorkloadProfile")
	if w == "" || w == "Custom" {
		// A custom workload profile leaves the power regulator in charge.
		if r := str(a, "PowerRegulator"); r != "" {
			b.PowerProfile = profile(r, hpeRegulator)
		} else {
			b.PowerProfile = profile(w, nil)
		}
	} else {
		b.PowerProfile = profile(w, hpeWorkloads)
	}
	secureBootAttr(b, "SecureBootStatus")
}

// dellDriver is Dell iDRAC 9/10 (PowerEdge).
type dellDriver struct{}

func (dellDriver) Name() string { return "dell" }

func (dellDriver) Attributes() []string {
	return []string{"BootMode", "SecureBoot", "SecureBootMode", "ProcVirtualization", "SriovGlobalEnable", "SysProfile", "LogicalProc"}
}

// dellID is "Installed-<component id>-<version>[__<FQDD>]".
var dellID = regexp.MustCompile(`^(Installed|Previous|Current|Available)-(\d+)-(.*?)(?:__(.+))?$`)

// Component names Dell components by component ID and FQDD, without the
// version that Dell puts in the member ID.
func (dellDriver) Component(m Member) (Component, string) {
	g := dellID.FindStringSubmatch(m.ID)
	if g == nil {
		return base(m, m.ID), RoleInstalled
	}
	key := g[2]
	if g[4] != "" {
		key += "__" + g[4]
	}
	c := base(m, key)
	if g[4] != "" {
		if cl := classify(strings.SplitN(g[4], ".", 2)[0]); cl != ClassOther {
			c.Class = cl // the FQDD's prefix (NIC., RAID., PSU., Disk.) is reliable
		}
	}
	switch g[1] {
	case "Installed":
		return c, RoleInstalled
	case "Previous":
		return c, RolePrevious
	}
	return c, RoleSkip
}

var dellProfiles = map[string]string{
	"PerfOptimized": PowerPerformance, "PerfWorkStationOptimized": PowerPerformance,
	"PerfPerWattOptimizedDapc": PowerBalanced, "PerfPerWattOptimizedOs": PowerBalanced,
	"DenseCfgOptimized": PowerSaving,
}

func (dellDriver) Normalize(b *BIOS) {
	a := b.Attributes
	b.BootMode = str(a, "BootMode")
	// Dell ties VT-d to ProcVirtualization; there is no separate attribute.
	b.Virtualization = Virtualization{CPU: enabled(a, "ProcVirtualization"), SRIOV: enabled(a, "SriovGlobalEnable")}
	b.PowerProfile = profile(str(a, "SysProfile"), dellProfiles)
	secureBootAttr(b, "SecureBoot")
}
