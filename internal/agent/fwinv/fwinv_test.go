package fwinv

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func member(js string) Member {
	var m Member
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		panic(err)
	}
	return m
}

func TestDriverFor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		vendor string
		oem    string
		want   string
	}{
		{"HPE", `{}`, "hpe"},
		{"", `{"Hpe":{}}`, "hpe"},
		{"", `{"Hp":{}}`, "hpe"},
		{"Hewlett Packard Enterprise", `{}`, "hpe"},
		{"Dell", `{}`, "dell"},
		{"", `{"Dell":{}}`, "dell"},
		{"Contoso", `{}`, "generic"},
		{"", ``, "generic"},
	}
	for _, tt := range tests {
		var oem map[string]json.RawMessage
		_ = json.Unmarshal([]byte(tt.oem), &oem)
		if got := DriverFor(tt.vendor, oem).Name(); got != tt.want {
			t.Errorf("DriverFor(%q, %s) = %s, want %s", tt.vendor, tt.oem, got, tt.want)
		}
	}
}

func TestComponents(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		driver  FirmwareDriver
		members []string
		want    []Component
	}{
		{
			name:   "generic uses the member ID",
			driver: genericDriver{},
			members: []string{
				`{"@odata.id":"/redfish/v1/UpdateService/FirmwareInventory/BMC","Id":"BMC","Name":"Contoso BMC Firmware","Version":"1.45","Updateable":true,"Status":{"State":"Enabled","Health":"OK"},"RelatedItem":[{"@odata.id":"/redfish/v1/Managers/BMC"}]}`,
				`{"@odata.id":"/redfish/v1/UpdateService/FirmwareInventory/X","Name":"Thing"}`,
			},
			want: []Component{
				{Key: "/redfish/v1/UpdateService/FirmwareInventory/X", Class: ClassOther, Name: "Thing"},
				{
					Key: "BMC", Class: ClassBMC, ID: "BMC", Name: "Contoso BMC Firmware", Version: "1.45", Updateable: true,
					Status: &Health{State: "Enabled", Health: "OK"}, RelatedItems: []string{"/redfish/v1/Managers/BMC"},
				},
			},
		},
		{
			name:   "HPE names by name and device context, not index",
			driver: hpeDriver{},
			members: []string{
				`{"Id":"1","Name":"System ROM","Version":"U54 v2.42","Oem":{"Hpe":{"DeviceContext":"System Board"}}}`,
				`{"Id":"2","Name":"iLO 6","Version":"1.68","Oem":{"Hpe":{"DeviceContext":"System Board"}}}`,
				`{"Id":"3","Name":"HPE Ethernet 10/25Gb 2-port SFP28","Version":"22.41.1000","Oem":{"Hpe":{"DeviceContext":"Slot 1"}}}`,
				`{"Id":"4","Name":"HPE Ethernet 10/25Gb 2-port SFP28","Version":"22.41.1000","Oem":{"Hpe":{"DeviceContext":"Slot 2"}}}`,
				`{"Id":"5","Name":"Power Supply Firmware","Version":"1.00"}`,
				`{"Id":"6","Name":"Power Supply Firmware","Version":"1.00"}`,
				`{"Id":"7","Version":"x"}`,
			},
			want: []Component{
				{Key: "7", Class: ClassOther, ID: "7", Version: "x"},
				{Key: "HPE Ethernet 10/25Gb 2-port SFP28 @ Slot 1", Class: ClassNIC, ID: "3", Name: "HPE Ethernet 10/25Gb 2-port SFP28", Version: "22.41.1000"},
				{Key: "HPE Ethernet 10/25Gb 2-port SFP28 @ Slot 2", Class: ClassNIC, ID: "4", Name: "HPE Ethernet 10/25Gb 2-port SFP28", Version: "22.41.1000"},
				{Key: "Power Supply Firmware", Class: ClassPSU, ID: "5", Name: "Power Supply Firmware", Version: "1.00"},
				{Key: "Power Supply Firmware #2", Class: ClassPSU, ID: "6", Name: "Power Supply Firmware", Version: "1.00"},
				{Key: "System ROM @ System Board", Class: ClassBIOS, ID: "1", Name: "System ROM", Version: "U54 v2.42"},
				{Key: "iLO 6 @ System Board", Class: ClassBMC, ID: "2", Name: "iLO 6", Version: "1.68"},
			},
		},
		{
			name:   "Dell drops the version from the ID and folds in the previous version",
			driver: dellDriver{},
			members: []string{
				`{"Id":"Installed-159-2.4.4","Name":"BIOS","Version":"2.4.4"}`,
				`{"Id":"Previous-159-2.3.1","Name":"BIOS","Version":"2.3.1"}`,
				`{"Id":"Available-159-2.5.0","Name":"BIOS","Version":"2.5.0"}`,
				`{"Id":"Installed-25227-7.10.70.00__iDRAC.Embedded.1-1","Name":"Integrated Dell Remote Access Controller","Version":"7.10.70.00"}`,
				`{"Id":"Installed-101548-23.0.4__NIC.Integrated.1-1-1","Name":"Broadcom Adv. Dual 25Gb Ethernet","Version":"23.0.4"}`,
				`{"Id":"Installed-0-00.1D.7D__PSU.Slot.1","Name":"PWR SPLY,800W","Version":"00.1D.7D"}`,
				`{"Id":"Current-1-x","Name":"Something"}`,
				`{"Id":"Lifecycle Controller","Name":"Lifecycle Controller","Version":"7.10"}`,
			},
			want: []Component{
				{Key: "0__PSU.Slot.1", Class: ClassPSU, ID: "Installed-0-00.1D.7D__PSU.Slot.1", Name: "PWR SPLY,800W", Version: "00.1D.7D"},
				{Key: "101548__NIC.Integrated.1-1-1", Class: ClassNIC, ID: "Installed-101548-23.0.4__NIC.Integrated.1-1-1", Name: "Broadcom Adv. Dual 25Gb Ethernet", Version: "23.0.4"},
				{Key: "159", Class: ClassBIOS, ID: "Installed-159-2.4.4", Name: "BIOS", Version: "2.4.4", PreviousVersion: "2.3.1"},
				{Key: "25227__iDRAC.Embedded.1-1", Class: ClassBMC, ID: "Installed-25227-7.10.70.00__iDRAC.Embedded.1-1", Name: "Integrated Dell Remote Access Controller", Version: "7.10.70.00"},
				{Key: "Lifecycle Controller", Class: ClassBMC, ID: "Lifecycle Controller", Name: "Lifecycle Controller", Version: "7.10"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var ms []Member
			for _, js := range tt.members {
				ms = append(ms, member(js))
			}
			if diff := cmp.Diff(tt.want, Components(tt.driver, ms)); diff != "" {
				t.Errorf("Components() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"System Programmable Logic Device": ClassCPLD,
		"Power Management Controller FW":   ClassOther,
		"HPE MR416i-o Gen11":               ClassStorageController,
		"PERC H755 Front":                  ClassStorageController,
		"Disk 0 in Backplane 1":            ClassDrive,
		"Mellanox ConnectX-6 Lx":           ClassNIC,
		"Embedded Video Controller":        ClassOther,
	}
	for name, want := range tests {
		if got := classify(name); got != want {
			t.Errorf("classify(%q) = %s, want %s", name, got, want)
		}
	}
}

func raw(t *testing.T, js string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestNormalize(t *testing.T) {
	t.Parallel()
	yes, no := ptr(true), ptr(false)
	tests := []struct {
		name   string
		driver FirmwareDriver
		attrs  string
		sb     *SecureBoot
		want   BIOS
	}{
		{
			name:   "HPE Gen11, workload profile",
			driver: hpeDriver{},
			attrs:  `{"BootMode":"Uefi","SecureBootStatus":"Enabled","ProcVirtualization":"Enabled","IntelProcVtd":"Enabled","Sriov":"Disabled","WorkloadProfile":"GeneralPowerEfficientCompute","AdminEmail":"ops@example.com"}`,
			want: BIOS{
				BootMode: "Uefi", SecureBoot: &SecureBoot{Enabled: yes},
				Virtualization: Virtualization{CPU: yes, IOMMU: yes, SRIOV: no},
				PowerProfile:   PowerProfile{Normalized: PowerBalanced, Raw: "GeneralPowerEfficientCompute"},
			},
		},
		{
			name:   "HPE AMD, custom workload falls back to the power regulator; SecureBoot resource wins",
			driver: hpeDriver{},
			attrs:  `{"ProcAmdIoVt":"Disabled","WorkloadProfile":"Custom","PowerRegulator":"StaticHighPerf","SecureBootStatus":"Disabled"}`,
			sb:     &SecureBoot{Enabled: yes, CurrentBoot: "Enabled"},
			want: BIOS{
				SecureBoot:     &SecureBoot{Enabled: yes, CurrentBoot: "Enabled"},
				Virtualization: Virtualization{IOMMU: no},
				PowerProfile:   PowerProfile{Normalized: PowerPerformance, Raw: "StaticHighPerf"},
			},
		},
		{
			name:   "HPE custom without a regulator",
			driver: hpeDriver{},
			attrs:  `{"WorkloadProfile":"Custom"}`,
			want:   BIOS{PowerProfile: PowerProfile{Normalized: PowerCustom, Raw: "Custom"}},
		},
		{
			name:   "Dell, the CHAP secret is not reported",
			driver: dellDriver{},
			attrs:  `{"BootMode":"Uefi","SecureBoot":"Enabled","ProcVirtualization":"Enabled","SriovGlobalEnable":"Disabled","SysProfile":"PerfPerWattOptimizedDapc","IscsiInitiatorChapSecret":"s3cret"}`,
			want: BIOS{
				BootMode: "Uefi", SecureBoot: &SecureBoot{Enabled: yes},
				Virtualization: Virtualization{CPU: yes, SRIOV: no},
				PowerProfile:   PowerProfile{Normalized: PowerBalanced, Raw: "PerfPerWattOptimizedDapc"},
			},
		},
		{
			name:   "Dell unknown profile is custom",
			driver: dellDriver{},
			attrs:  `{"SysProfile":"Custom","ProcVirtualization":"Maybe"}`,
			want:   BIOS{PowerProfile: PowerProfile{Normalized: PowerCustom, Raw: "Custom"}},
		},
		{
			name:   "generic (DMTF mockup)",
			driver: genericDriver{},
			attrs:  `{"AdminPhone":"","BootMode":"Uefi","PowerProfile":"MaxPerf","ProcHyperthreading":"Enabled"}`,
			want:   BIOS{BootMode: "Uefi", PowerProfile: PowerProfile{Normalized: PowerPerformance, Raw: "MaxPerf"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := BIOS{Attributes: Allowed(tt.driver, raw(t, tt.attrs)), SecureBoot: tt.sb}
			for k := range b.Attributes {
				if k == "IscsiInitiatorChapSecret" || k == "AdminEmail" || k == "AdminPhone" {
					t.Errorf("attribute %s not filtered", k)
				}
			}
			tt.driver.Normalize(&b)
			b.Attributes = nil
			if diff := cmp.Diff(tt.want, b); diff != "" {
				t.Errorf("Normalize() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAllowedEmpty(t *testing.T) {
	t.Parallel()
	if got := Allowed(dellDriver{}, raw(t, `{"Other":"x"}`)); got != nil {
		t.Errorf("Allowed() = %v, want nil", got)
	}
}

func TestPending(t *testing.T) {
	t.Parallel()
	cur := `{"WorkloadProfile":"GeneralPowerEfficientCompute","Sriov":"Enabled","AdminPhone":"1","N":1}`
	tests := []struct {
		name      string
		pending   string
		want      bool
		wantNames []string
	}{
		{"HPE full set, no change", `{"WorkloadProfile":"GeneralPowerEfficientCompute","Sriov":"Enabled","AdminPhone":"1","N":1.0}`, false, nil},
		{"HPE full set, one change", `{"WorkloadProfile":"Virtualization-MaxPerformance","Sriov":"Enabled","AdminPhone":"1","N":1}`, true, []string{"WorkloadProfile"}},
		{"Dell only changes, not allowlisted", `{"AdminPhone":"2"}`, true, nil},
		{"new attribute", `{"Sriov":"Enabled","ProcVirtualization":"Enabled"}`, true, []string{"ProcVirtualization"}},
		{"empty", `{}`, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, names := Pending(hpeDriver{}, raw(t, cur), raw(t, tt.pending))
			if got != tt.want || !cmp.Equal(names, tt.wantNames) {
				t.Errorf("Pending() = %v %v, want %v %v", got, names, tt.want, tt.wantNames)
			}
		})
	}
	if jsonEqual(json.RawMessage(`{`), json.RawMessage(`1`)) {
		t.Error("invalid JSON compared equal")
	}
}

func TestResources(t *testing.T) {
	t.Parallel()
	r := &Report{
		Version: ReportVersion,
		Status:  Status{State: StateAvailable, Vendor: "Dell", Driver: "dell", Auth: "configured", BMC: &BMC{Model: "iDRAC 9"}},
		Components: []Component{
			{Key: "159", Class: ClassBIOS, ID: "Installed-159-2.4.4", Version: "2.4.4"},
			{Key: "bad\x00name", Class: ClassOther},
		},
		BIOS: &BIOS{BootMode: "Uefi"},
	}
	rs, err := r.Resources()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, res := range rs {
		k := res.GetKey()
		if k.GetLayer() != agentv1.Layer_LAYER_FIRMWARE || k.GetApiVersion() != APIVersion || res.GetResourceVersion() == "" {
			t.Errorf("bad resource %v", k)
		}
		got = append(got, k.GetKind()+"/"+k.GetName())
	}
	if diff := cmp.Diff([]string{"FirmwareStatus/firmware", "FirmwareComponent/159", "BIOSSettings/bios"}, got); diff != "" {
		t.Errorf("resources (-want +got):\n%s", diff)
	}
	var st Status
	if err = json.Unmarshal(rs[0].GetJson(), &st); err != nil || st.ComponentCount != 2 || st.Auth != "configured" {
		t.Errorf("status = %+v, %v", st, err)
	}
	again, _ := r.Resources()
	if again[1].GetResourceVersion() != rs[1].GetResourceVersion() {
		t.Error("resource version not stable")
	}

	na, err := NotAvailable(StateNotAvailable, ReasonNoBMC, "no SMBIOS").Resources()
	if err != nil || len(na) != 1 || na[0].GetKey().GetKind() != "FirmwareStatus" {
		t.Errorf("NotAvailable resources = %v, %v", na, err)
	}
}
