package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/bmc"
	"github.com/garymackenzie/blueprint/internal/agent/bmclink"
	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// fakeFirmware answers with reports or errors in turn, the last repeatedly.
type fakeFirmware struct {
	mu    sync.Mutex
	out   []*fwinv.Report
	errs  []error
	calls int
}

func (f *fakeFirmware) Firmware(context.Context) (*fwinv.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := min(f.calls, len(f.out)-1)
	f.calls++
	return f.out[i], f.errs[i]
}

func (f *fakeFirmware) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

var server = fstest.MapFS{"sys/class/dmi/id/sys_vendor": {Data: []byte("Dell Inc.\n")}}

func available(keys ...string) *fwinv.Report {
	r := &fwinv.Report{Version: fwinv.ReportVersion, Status: fwinv.Status{State: fwinv.StateAvailable, Driver: "dell"}, BIOS: &fwinv.BIOS{BootMode: "Uefi"}}
	for _, k := range keys {
		r.Components = append(r.Components, fwinv.Component{Key: k, Class: fwinv.ClassOther, Version: "1"})
	}
	return r
}

func firmwareKinds(st *observe.State) map[string]int {
	out := map[string]int{}
	for _, r := range st.Resources(isFirmware) {
		out[r.GetKey().GetKind()]++
	}
	return out
}

func TestNodeFirmwareReport(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		root    fstest.MapFS
		src     firmwareSource
		reason  string
		state   string
		message string
	}{
		{name: "Raspberry Pi: no SMBIOS, the helper isn't asked", root: fstest.MapFS{}, src: &fakeFirmware{errs: []error{errors.New("must not be called")}, out: []*fwinv.Report{nil}}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoBMC},
		{name: "turned off", root: server, state: fwinv.StateNotAvailable, reason: fwinv.ReasonDisabled},
		{name: "helper not installed", root: server, src: &fakeFirmware{out: []*fwinv.Report{nil}, errs: []error{bmc.ErrNoHelper}}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonHelperNotInstalled, message: "Dell Inc."},
		{name: "helper failed", root: server, src: &fakeFirmware{out: []*fwinv.Report{nil}, errs: []error{errors.New("reading the BMC helper's report: EOF")}}, state: fwinv.StateDegraded, reason: fwinv.ReasonBMCError, message: "EOF"},
		{name: "report", root: server, src: &fakeFirmware{out: []*fwinv.Report{available("a")}, errs: []error{nil}}, state: fwinv.StateAvailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			n := &nodeFirmware{src: tt.src, root: tt.root}
			r := n.report(t.Context())
			if r.Status.State != tt.state || r.Status.Reason != tt.reason || !strings.Contains(r.Status.Message, tt.message) {
				t.Errorf("status = %+v", r.Status)
			}
		})
	}
}

type fakeLink struct {
	l   fwinv.Link
	err error
}

func (f fakeLink) Link(context.Context) (fwinv.Link, error) { return f.l, f.err }

func TestNodeFirmwareLink(t *testing.T) {
	t.Parallel()
	down := fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonHIDown, "dial tcp 169.254.1.1:443: no route to host")
	tests := []struct {
		name   string
		link   linkSource
		report *fwinv.Report
		reason string
		link2  string // the link state reported, "" for none
	}{
		{name: "no link helper", link: fakeLink{err: bmclink.ErrNoHelper}, report: down, reason: fwinv.ReasonHIDown},
		{name: "link helper broken", link: fakeLink{err: errors.New("EOF")}, report: down, reason: fwinv.ReasonHIConfigFailed, link2: bmclink.StateFailed},
		{name: "managed elsewhere and unreachable", link: fakeLink{l: fwinv.Link{State: bmclink.StateManaged, Manager: "NetworkManager", Message: "NetworkManager manages idrac"}}, report: down, reason: fwinv.ReasonHIManagedElsewhere, link2: bmclink.StateManaged},
		{name: "configuring failed", link: fakeLink{l: fwinv.Link{State: bmclink.StateFailed, Message: "EPERM"}}, report: down, reason: fwinv.ReasonHIConfigFailed, link2: bmclink.StateFailed},
		{name: "NIC not found", link: fakeLink{l: fwinv.Link{State: bmclink.StateNotFound}}, report: down, reason: fwinv.ReasonHIDown, link2: bmclink.StateNotFound},
		{name: "configured and read", link: fakeLink{l: fwinv.Link{State: bmclink.StateConfigured, Interface: "idrac", Address: "169.254.1.2/24"}}, report: available("a"), link2: bmclink.StateConfigured},
		{name: "managed elsewhere but reachable", link: fakeLink{l: fwinv.Link{State: bmclink.StateManaged}}, report: available("a"), link2: bmclink.StateManaged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			copied := *tt.report
			n := &nodeFirmware{src: &fakeFirmware{out: []*fwinv.Report{&copied}, errs: []error{nil}}, link: tt.link, root: server}
			r := n.report(t.Context())
			if r.Status.Reason != tt.reason {
				t.Errorf("reason = %q, want %q (%s)", r.Status.Reason, tt.reason, r.Status.Message)
			}
			got := ""
			if r.Status.Link != nil {
				got = r.Status.Link.State
			}
			if got != tt.link2 {
				t.Errorf("link = %q, want %q", got, tt.link2)
			}
		})
	}
}

func TestNodeFirmwareCollect(t *testing.T) {
	t.Parallel()
	degraded := fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonAuthFailed, "401")
	gone := fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonNoCredentials, "removed")
	src := &fakeFirmware{
		out:  []*fwinv.Report{available("bios", "nic"), available("bios"), degraded, gone},
		errs: []error{nil, nil, nil, nil},
	}
	st := observe.NewState()
	osRes := &agentv1.Resource{Key: &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_OS, ApiVersion: "node.blueprint.dev/v1alpha1", Kind: "Package", Name: "a"}, ResourceVersion: "1", Json: []byte("{}")}
	st.Upsert(osRes)
	var logs bytes.Buffer
	n := &nodeFirmware{src: src, root: server, state: st, log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}

	steps := []struct {
		want map[string]int
		log  string
	}{
		{map[string]int{"FirmwareStatus": 1, "FirmwareComponent": 2, "BIOSSettings": 1}, "firmware inventory collected"},
		{map[string]int{"FirmwareStatus": 1, "FirmwareComponent": 1, "BIOSSettings": 1}, "firmware inventory changed"},
		{map[string]int{"FirmwareStatus": 1, "FirmwareComponent": 1, "BIOSSettings": 1}, "firmware inventory degraded"}, // retained
		{map[string]int{"FirmwareStatus": 1}, "reason=no-credentials"},                                                  // a fact: removed
	}
	for i, s := range steps {
		logs.Reset()
		n.collect(t.Context())
		if got := firmwareKinds(st); !mapsEqual(got, s.want) {
			t.Errorf("step %d: firmware kinds %v, want %v", i, got, s.want)
		}
		if !strings.Contains(logs.String(), s.log) {
			t.Errorf("step %d: log %q, want %q", i, logs.String(), s.log)
		}
	}
	if st.Len() != 2 {
		t.Errorf("the OS layer was touched: %d resources held", st.Len())
	}

	// A collection interrupted by shutdown changes nothing.
	stopped, stop := context.WithCancel(t.Context())
	stop()
	n.src = &fakeFirmware{out: []*fwinv.Report{available("x", "y", "z")}, errs: []error{nil}}
	n.collect(stopped)
	if st.Len() != 2 {
		t.Error("a cancelled collection changed the state")
	}
	// A report that can't be encoded is logged, not applied.
	bad := available()
	bad.BIOS.Attributes = map[string]any{"x": make(chan int)}
	n.src = &fakeFirmware{out: []*fwinv.Report{bad}, errs: []error{nil}}
	n.collect(t.Context())
	if st.Len() != 2 {
		t.Error("an unencodable report changed the state")
	}
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestNodeFirmwareRun(t *testing.T) {
	t.Parallel()
	src := &fakeFirmware{out: []*fwinv.Report{available("a")}, errs: []error{nil}}
	n := &nodeFirmware{src: src, root: server, state: observe.NewState(), interval: 10 * time.Millisecond, log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	waitFor(t, "two collections", func() bool { return src.count() >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

func TestNewNodeFirmware(t *testing.T) {
	t.Parallel()
	n := newNodeFirmware(observe.NewState(), "", "/run/l.sock", 0, slog.New(slog.DiscardHandler))
	if n.src != nil || n.link != nil || n.interval != defaultFirmwareInterval {
		t.Errorf("src %v, link %v, interval %v", n.src, n.link, n.interval)
	}
	n = newNodeFirmware(nil, "/run/x.sock", "/run/l.sock", time.Hour, nil)
	if c, ok := n.src.(bmc.Client); !ok || c.Socket != "/run/x.sock" {
		t.Error("socket not used")
	}
	if c, ok := n.link.(bmclink.Client); !ok || c.Socket != "/run/l.sock" {
		t.Error("link socket not used")
	}
	if newNodeFirmware(nil, "/run/x.sock", "", time.Hour, nil).link != nil {
		t.Error("link helper not turned off")
	}
}

func TestPrintFirmware(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	if err := PrintFirmware(t.Context(), &b, t.TempDir()+"/absent.sock", t.TempDir()+"/absent-link.sock"); err != nil {
		t.Fatal(err)
	}
	// On a test machine: no SMBIOS (no-bmc) or no helper; either is "not available".
	if !strings.Contains(b.String(), `"state": "not-available"`) {
		t.Errorf("PrintFirmware() = %s", b.String())
	}
	if err := PrintFirmware(t.Context(), failingWriter{}, "", ""); err == nil {
		t.Error("write error not returned")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
