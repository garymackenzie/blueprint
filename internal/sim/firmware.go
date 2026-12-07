package sim

import (
	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// nodeAPIVersion is what the real node agent reports its kinds under.
const nodeAPIVersion = "node.blueprint.dev/v1alpha1"

// seedFirmware reports the firmware layer the way the node agent does
// (ADR-0017): FirmwareStatus always, and on HPE and Dell sites the
// components and BIOS settings. A few sites differ, so the demo has drift to
// show: about one in ten runs the previous BIOS, about one in twenty has
// Secure Boot off (none with FleetOptions.Clean).
func (a *Agent) seedFirmware(s *Site) {
	hw := s.Profile.Hardware
	put := func(kind, name string, body any) {
		a.put(agentv1.Layer_LAYER_FIRMWARE, nodeAPIVersion, kind, "", name, body)
	}
	if hw.BMC == "" {
		put("FirmwareStatus", "firmware", map[string]any{
			"state": "not-available", "reason": "no-bmc", "message": "no SMBIOS: this machine has no BMC", "componentCount": 0,
		})
		return
	}
	n := seed(s.Name, "firmware")
	oldBIOS, secureBootOff := !s.clean && n%10 == 0, !s.clean && n%20 == 7
	var biosVersion string
	for _, c := range hw.Firmware {
		version, previous := c.Version, c.Previous
		if c.Class == "bios" {
			if oldBIOS && previous != "" {
				version, previous = previous, ""
			}
			biosVersion = version
		}
		put("FirmwareComponent", c.Key, map[string]any{
			"class": c.Class, "id": c.ID, "name": c.Name, "version": version, "previousVersion": previous,
			"manufacturer": hw.Vendor, "updateable": true, "status": map[string]string{"state": "Enabled", "health": "OK"},
		})
	}
	sb := !secureBootOff
	bmcModel, bmcVersion, driver, attrs, power := "iLO 6", "iLO 6 v1.68", "hpe", map[string]any{
		"BootMode": "Uefi", "ProcVirtualization": "Enabled", "IntelProcVtd": "Enabled", "Sriov": "Enabled",
		"WorkloadProfile": "GeneralPowerEfficientCompute", "PowerRegulator": "DynamicPowerSavings", "SecureBootStatus": onOff(sb),
	}, map[string]string{"normalized": "balanced", "raw": "GeneralPowerEfficientCompute"}
	virt := map[string]bool{"cpu": true, "iommu": true, "sriov": true}
	if hw.Vendor == "Dell" {
		bmcModel, bmcVersion, driver = "16G Monolithic", "7.10.70.00", "dell"
		attrs = map[string]any{
			"BootMode": "Uefi", "ProcVirtualization": "Enabled", "SriovGlobalEnable": "Disabled", "LogicalProc": "Enabled",
			"SysProfile": "PerfPerWattOptimizedDapc", "SecureBoot": onOff(sb), "SecureBootMode": "DeployedMode",
		}
		power = map[string]string{"normalized": "balanced", "raw": "PerfPerWattOptimizedDapc"}
		virt = map[string]bool{"cpu": true, "sriov": false}
	}
	put("BIOSSettings", "bios", map[string]any{
		"biosVersion": biosVersion, "bootMode": "Uefi", "virtualization": virt, "powerProfile": power, "pendingChanges": false,
		"secureBoot": map[string]any{"enabled": sb, "currentBoot": onOff(sb)}, "attributes": attrs,
	})
	put("FirmwareStatus", "firmware", map[string]any{
		"state": "available", "access": "host-interface", "vendor": hw.Vendor, "model": hw.Model, "driver": driver, "auth": "configured",
		"componentCount": len(hw.Firmware),
		"bmc":            map[string]string{"model": bmcModel, "firmwareVersion": bmcVersion, "redfishVersion": "1.17.0", "address": "https://169.254.1.1"},
		"link":           map[string]string{"state": "already-configured", "interface": "usb0"},
	})
}

func onOff(b bool) string {
	if b {
		return "Enabled"
	}
	return "Disabled"
}
