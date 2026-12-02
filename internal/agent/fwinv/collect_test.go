package fwinv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/agent/redfish"
	"github.com/garymackenzie/blueprint/internal/agent/redfish/redfishtest"
)

// The fixtures: DMTF's public-rackmount1 mockup (BSD-3-Clause, see its
// LICENSE.md; trimmed to what is read), and HPE iLO 6 and Dell iDRAC 9
// trees written by hand from the vendors' published Redfish references.

func keys(cs []Component) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Key+"="+c.Class)
	}
	return out
}

func TestCollectFixtures(t *testing.T) {
	t.Parallel()
	yes, no := ptr(true), ptr(false)
	tests := []struct {
		name     string
		tree     string
		noExpand bool
		hostUUID string
		status   Status
		comps    []string
		bios     BIOS
	}{
		{
			name: "DMTF public-rackmount1", tree: "dmtf-public-rackmount1",
			status: Status{
				State: StateAvailable, Vendor: "Contoso", Model: "3500", Driver: "generic", ComponentCount: 3,
				BMC: &BMC{Model: "Joo Janta 200", FirmwareVersion: "1.45.455b66-rev4", RedfishVersion: "1.15.0"},
			},
			comps: []string{"BIOS=bios", "BMC=bmc", "SS=storage-controller"},
			bios: BIOS{
				BIOSVersion: "P79 v1.45 (12/06/2017)", SecureBoot: &SecureBoot{Enabled: no, CurrentBoot: "Disabled", Mode: "UserMode"},
				BootMode: "Uefi", PowerProfile: PowerProfile{Normalized: PowerPerformance, Raw: "MaxPerf"},
				PendingChanges: true, PendingAttributes: []string{"ProcTurboMode"},
				Attributes: map[string]any{"BootMode": "Uefi", "PowerProfile": "MaxPerf", "ProcHyperthreading": "Enabled", "ProcTurboMode": "Enabled"},
			},
		},
		{
			name: "DMTF without $expand", tree: "dmtf-public-rackmount1", noExpand: true,
			status: Status{
				State: StateAvailable, Vendor: "Contoso", Model: "3500", Driver: "generic", ComponentCount: 3,
				BMC: &BMC{Model: "Joo Janta 200", FirmwareVersion: "1.45.455b66-rev4", RedfishVersion: "1.15.0"},
			},
			comps: []string{"BIOS=bios", "BMC=bmc", "SS=storage-controller"},
		},
		{
			name: "HPE iLO 6", tree: "hpe-ilo6", hostUUID: "37383638-3330-5a43-3244-315830414243",
			status: Status{
				State: StateAvailable, Vendor: "HPE", Model: "ProLiant DL360 Gen11", Driver: "hpe", ComponentCount: 10,
				BMC: &BMC{Model: "iLO 6", FirmwareVersion: "iLO 6 v1.68", RedfishVersion: "1.13.0"},
			},
			comps: []string{
				"HPE 960GB SATA 6G Mixed Use SSD @ Slot 3 Port 1 Box 1 Bay 1=drive",
				"HPE Ethernet 10/25Gb 2-port SFP28 BCM57414 OCP3 Adapter @ OCP 3.0 Slot 10=nic",
				"HPE MR416i-o Gen11 @ Slot 3=storage-controller",
				"Power Management Controller FW Bootloader @ System Board=other",
				"Power Supply Firmware @ Bay 1=psu",
				"Power Supply Firmware @ Bay 2=psu",
				"Redundant System ROM @ System Board=bios",
				"System Programmable Logic Device @ System Board=cpld",
				"System ROM @ System Board=bios",
				"iLO 6 @ System Board=bmc",
			},
			bios: BIOS{
				BIOSVersion: "U54 v2.42 (03/12/2026)", SecureBoot: &SecureBoot{Enabled: yes, CurrentBoot: "Enabled", Mode: "UserMode"},
				BootMode: "Uefi", Virtualization: Virtualization{CPU: yes, IOMMU: yes, SRIOV: yes},
				PowerProfile:   PowerProfile{Normalized: PowerBalanced, Raw: "GeneralPowerEfficientCompute"},
				PendingChanges: true, PendingAttributes: []string{"WorkloadProfile"},
				Attributes: map[string]any{
					"BootMode": "Uefi", "IntelProcVtd": "Enabled", "PowerRegulator": "DynamicPowerSavings", "ProcHyperthreading": "Enabled",
					"ProcVirtualization": "Enabled", "SecureBootStatus": "Enabled", "Sriov": "Enabled", "WorkloadProfile": "GeneralPowerEfficientCompute",
				},
			},
		},
		{
			name: "Dell iDRAC 9", tree: "dell-idrac9",
			status: Status{
				State: StateAvailable, Vendor: "Dell", Model: "PowerEdge R660", Driver: "dell", ComponentCount: 9,
				BMC: &BMC{Model: "17G Monolithic", FirmwareVersion: "7.10.70.00", RedfishVersion: "1.17.0"},
			},
			comps: []string{
				"0__PSU.Slot.1=psu", "0__PSU.Slot.2=psu", "101548__NIC.Integrated.1-1-1=nic", "101548__NIC.Integrated.1-2-1=nic",
				"103108__RAID.SL.1-1=storage-controller", "104291__Disk.Bay.0=drive", "159=bios",
				"25227__iDRAC.Embedded.1-1=bmc", "28897__CPLD.Embedded.1=cpld",
			},
			bios: BIOS{
				BIOSVersion: "2.4.4", SecureBoot: &SecureBoot{Enabled: yes, CurrentBoot: "Enabled", Mode: "DeployedMode"},
				BootMode: "Uefi", Virtualization: Virtualization{CPU: yes, SRIOV: no},
				PowerProfile: PowerProfile{Normalized: PowerBalanced, Raw: "PerfPerWattOptimizedDapc"},
				Attributes: map[string]any{
					"BootMode": "Uefi", "LogicalProc": "Enabled", "ProcVirtualization": "Enabled", "SecureBoot": "Enabled",
					"SecureBootMode": "DeployedMode", "SriovGlobalEnable": "Disabled", "SysProfile": "PerfPerWattOptimizedDapc",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := redfishtest.New(t, os.DirFS("testdata/"+tt.tree), redfishtest.Options{Username: "ro", Password: "pw", NoExpand: tt.noExpand})
			c, err := redfish.New(redfish.Config{Endpoint: srv.URL, Username: "ro", Password: "pw"})
			if err != nil {
				t.Fatal(err)
			}
			r, err := Collect(t.Context(), c, tt.hostUUID)
			if err != nil {
				t.Fatal(err)
			}
			if r.Version != ReportVersion {
				t.Errorf("Version = %d", r.Version)
			}
			if diff := cmp.Diff(tt.status, r.Status); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.comps, keys(r.Components)); diff != "" {
				t.Errorf("components mismatch (-want +got):\n%s", diff)
			}
			if tt.bios.BIOSVersion != "" {
				if diff := cmp.Diff(&tt.bios, r.BIOS); diff != "" {
					t.Errorf("BIOS mismatch (-want +got):\n%s", diff)
				}
			}
			out, _ := json.Marshal(r)
			for _, secret := range []string{"fixture-not-a-real-secret", "ops@example.com", "STORE-0042", `"pw"`} {
				if strings.Contains(string(out), secret) {
					t.Errorf("report contains %q", secret)
				}
			}
		})
	}
}

func TestCollectDellPreviousVersion(t *testing.T) {
	t.Parallel()
	srv := redfishtest.New(t, os.DirFS("testdata/dell-idrac9"), redfishtest.Options{})
	c, _ := redfish.New(redfish.Config{Endpoint: srv.URL})
	r, err := Collect(t.Context(), c, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, comp := range r.Components {
		if comp.Key == "159" && (comp.Version != "2.4.4" || comp.PreviousVersion != "2.3.1") {
			t.Errorf("BIOS component = %+v", comp)
		}
	}
}

// fakeGetter answers from JSON documents by path, or with errors.
type fakeGetter struct {
	docs map[string]string
	errs map[string]error
}

func (f fakeGetter) Get(_ context.Context, ref string, v any) error {
	if err, ok := f.errs[ref]; ok {
		return err
	}
	doc, ok := f.docs[ref]
	if !ok {
		return redfish.ErrNotFound
	}
	return json.Unmarshal([]byte(doc), v)
}

func minimal() map[string]string {
	return map[string]string{
		"/redfish/v1": `{"Vendor":"Dell","Systems":{"@odata.id":"/s"},"Managers":{"@odata.id":"/m"},"UpdateService":{"@odata.id":"/u"}}`,
		"/s":          `{"Members":[{"@odata.id":"/s/1"},{"@odata.id":"/s/2"},7]}`,
		"/s/1":        `{"Model":"one","UUID":"aaaa"}`,
		"/s/2":        `{"Model":"two","UUID":"BBBB","Manufacturer":"Dell Inc."}`,
		"/m":          `{"Members":[{"@odata.id":"/m/1"}]}`,
		"/m/1":        `{"Name":"Manager"}`,
		"/u":          `{"FirmwareInventory":{"@odata.id":"/u/fi"}}`,
		"/u/fi":       `{"Members":[{"@odata.id":"/u/fi/a"},{"@odata.id":"/u/fi/b"},"bad"]}`,
		"/u/fi/a":     `{"Id":"Installed-159-1","Name":"BIOS","Version":"1"}`,
		"/u/fi/b":     `{"Id":"Installed-25227-2__iDRAC.Embedded.1-1","Name":"iDRAC","Version":"2"}`,
	}
}

func TestCollectErrors(t *testing.T) {
	t.Parallel()
	errBusy := &redfish.StatusError{Code: 503}
	tests := []struct {
		name        string
		edit        func(docs map[string]string, errs map[string]error)
		hostUUID    string
		wantErr     error
		wantModel   string
		unavailable []string
	}{
		{name: "root unreachable", edit: func(_ map[string]string, e map[string]error) { e["/redfish/v1"] = errBusy }, wantErr: errBusy},
		{name: "credentials refused", edit: func(_ map[string]string, e map[string]error) { e["/s"] = redfish.ErrUnauthorized }, wantErr: redfish.ErrUnauthorized},
		{name: "system unreadable", edit: func(_ map[string]string, e map[string]error) { e["/s/1"] = errBusy }, wantErr: errBusy},
		{name: "no systems link", edit: func(d map[string]string, _ map[string]error) { d["/redfish/v1"] = `{}` }, wantErr: errAny},
		{name: "no systems", edit: func(d map[string]string, _ map[string]error) { d["/s"] = `{"Members":[]}` }, wantErr: errAny},
		{
			name: "matches the host UUID, manager from the collection, one member unparsable", hostUUID: "bbbb", wantModel: "two",
			unavailable: []string{"firmwareInventory"},
		},
		{
			name: "manager, update service and members failing", wantModel: "one",
			edit: func(d map[string]string, e map[string]error) {
				e["/m/1"] = errBusy
				d["/u/fi"] = `{"Members":[{"@odata.id":"/u/fi/a"},{"@odata.id":"/u/fi/c"}]}`
			},
			unavailable: []string{"firmwareInventory", "manager"},
		},
		{
			name: "no update service, no manager", wantModel: "one",
			edit: func(d map[string]string, _ map[string]error) {
				d["/redfish/v1"] = `{"Systems":{"@odata.id":"/s"}}`
			},
			unavailable: []string{"firmwareInventory", "manager"},
		},
		{
			name: "update service without inventory, manager collection fails", wantModel: "one",
			edit:        func(d map[string]string, e map[string]error) { d["/u"] = `{}`; e["/m"] = errBusy },
			unavailable: []string{"firmwareInventory", "manager"},
		},
		{
			name: "update service fails, empty manager collection", wantModel: "one",
			edit:        func(d map[string]string, e map[string]error) { e["/u"] = errBusy; d["/m"] = `{"Members":[]}` },
			unavailable: []string{"firmwareInventory", "manager"},
		},
		{
			name: "BIOS and Secure Boot fail", wantModel: "one",
			edit: func(d map[string]string, e map[string]error) {
				d["/s/1"] = `{"Model":"one","Bios":{"@odata.id":"/b"},"SecureBoot":{"@odata.id":"/sb"}}`
				d["/u/fi"] = `{"Members":[]}`
				e["/b"], e["/sb"] = errBusy, errBusy
			},
			unavailable: []string{"bios"},
		},
		{
			name: "pending settings fail", wantModel: "one",
			edit: func(d map[string]string, e map[string]error) {
				d["/s/1"] = `{"Model":"one","Bios":{"@odata.id":"/b"}}`
				d["/b"] = `{"Attributes":{"SysProfile":"PerfOptimized"},"@Redfish.Settings":{"SettingsObject":{"@odata.id":"/b/s"}}}`
				d["/u/fi"] = `{"Members":[]}`
				e["/b/s"] = errBusy
			},
			unavailable: []string{"bios"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := fakeGetter{docs: minimal(), errs: map[string]error{}}
			if tt.edit != nil {
				tt.edit(g.docs, g.errs)
			}
			r, err := Collect(t.Context(), g, tt.hostUUID)
			if tt.wantErr != nil {
				if err == nil || (!errors.Is(tt.wantErr, errAny) && !errors.Is(err, tt.wantErr)) {
					t.Fatalf("Collect() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Status.Model != tt.wantModel {
				t.Errorf("Model = %q, want %q", r.Status.Model, tt.wantModel)
			}
			var got []string
			for k := range r.Status.Unavailable {
				got = append(got, k)
			}
			if !cmp.Equal(len(got), len(tt.unavailable)) {
				t.Errorf("Unavailable = %v, want %v", r.Status.Unavailable, tt.unavailable)
			}
			for _, k := range tt.unavailable {
				if r.Status.Unavailable[k] == "" {
					t.Errorf("Unavailable[%s] missing: %v", k, r.Status.Unavailable)
				}
			}
			wantState := StateAvailable
			if len(tt.unavailable) > 0 {
				wantState = StateDegraded
			}
			if r.Status.State != wantState || (wantState == StateDegraded && r.Status.Reason != ReasonBMCError) {
				t.Errorf("state = %s/%s, want %s", r.Status.State, r.Status.Reason, wantState)
			}
		})
	}
}

// errAny marks cases where any error will do.
var errAny = errors.New("any error")

func TestCollectCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	g := cancelGetter{fakeGetter: fakeGetter{docs: minimal()}, cancel: cancel, at: "/m/1"}
	if _, err := Collect(ctx, g, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Collect() = %v, want context.Canceled", err)
	}
}

// cancelGetter cancels the context when asked for one path.
type cancelGetter struct {
	fakeGetter
	cancel func()
	at     string
}

func (c cancelGetter) Get(ctx context.Context, ref string, v any) error {
	if ref == c.at {
		c.cancel()
		return ctx.Err()
	}
	return c.fakeGetter.Get(ctx, ref, v)
}
