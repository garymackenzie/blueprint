package bmc

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/redfish/redfishtest"
)

// dmi builds an SMBIOS table with one Redfish host interface (USB v1
// device 413c:a102) whose service is at ip:port.
func dmi(ip string, port int) []byte {
	rec := make([]byte, 91)
	rec[16], rec[17] = 1, 1 // static, IPv4
	copy(rec[18:], net.ParseIP("169.254.1.2").To4())
	a := net.ParseIP(ip)
	if v4 := a.To4(); v4 != nil {
		rec[51] = 1
		copy(rec[52:], v4)
		copy(rec[68:], net.CIDRMask(8, 32))
	} else {
		rec[51] = 2
		copy(rec[52:], a)
		copy(rec[68:], net.CIDRMask(64, 128))
	}
	binary.LittleEndian.PutUint16(rec[84:], uint16(port))
	ifData := []byte{0x02, 0x3c, 0x41, 0x02, 0xa1, 0}
	body := append([]byte{0x40, byte(len(ifData))}, ifData...)
	body = append(body, 1, 0x04, byte(len(rec)))
	body = append(body, rec...)
	t42 := append([]byte{42, byte(4 + len(body)), 0, 0}, body...)
	t42 = append(t42, 0, 0)
	return append(t42, 127, 4, 0, 0, 0, 0)
}

func hostRoot(table []byte) fstest.MapFS {
	root := fstest.MapFS{productUUID: {Data: []byte("4C4C4544-0042-4310-8031-B4C04F313233\n")}}
	if table != nil {
		root["sys/firmware/dmi/tables/DMI"] = &fstest.MapFile{Data: table}
	}
	return root
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func credDir(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, CredentialName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCollect(t *testing.T) {
	t.Parallel()
	srv := redfishtest.New(t, os.DirFS("../fwinv/testdata/dell-idrac9"), redfishtest.Options{Username: "ro", Password: "pw"})
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	pin := hex.EncodeToString(sum[:])
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	badCA := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badCA, []byte("not a certificate"), 0o600)
	busy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(busy.Close)
	bu, _ := url.Parse(busy.URL)
	busyPort, _ := strconv.Atoi(bu.Port())
	closed, _ := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()

	good := credDir(t, "ro:pw\n")
	hi := hostRoot(dmi("127.0.0.1", port))
	tests := []struct {
		name       string
		root       fstest.MapFS
		env        map[string]string
		state      string
		reason     string
		auth       string
		components int
	}{
		{name: "turned off", root: hi, env: map[string]string{"BP_BMC_ACCESS": "off"}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonDisabled},
		{name: "bad access setting", root: hi, env: map[string]string{"BP_BMC_ACCESS": "sideways"}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonBMCError},
		{name: "bad pin setting", root: hi, env: map[string]string{"BP_BMC_TLS_PIN": "abc"}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonBMCError},
		{name: "relay is a stub", root: hi, env: map[string]string{"BP_BMC_ACCESS": "relay"}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonRelayNotImpl},
		{name: "Raspberry Pi: no SMBIOS", root: hostRoot(nil), state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoBMC},
		{name: "no host interface", root: hostRoot([]byte{127, 4, 0, 0, 0, 0}), state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoBMC},
		{name: "malformed SMBIOS", root: hostRoot([]byte{42, 2, 0, 0, 0, 0}), state: fwinv.StateDegraded, reason: fwinv.ReasonHIDown},
		{
			name: "Host Interface, credentials, self-signed certificate accepted", root: hi,
			env:   map[string]string{"CREDENTIALS_DIRECTORY": good},
			state: fwinv.StateAvailable, auth: "configured", components: 9,
		},
		{name: "no credentials", root: hi, state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoCredentials, auth: "none"},
		{name: "credentials directory without ours", root: hi, env: map[string]string{"CREDENTIALS_DIRECTORY": t.TempDir()}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoCredentials, auth: "none"},
		{name: "malformed credential", root: hi, env: map[string]string{"CREDENTIALS_DIRECTORY": credDir(t, "just-a-password")}, state: fwinv.StateNotAvailable, reason: fwinv.ReasonNoCredentials},
		{name: "wrong password", root: hi, env: map[string]string{"CREDENTIALS_DIRECTORY": credDir(t, "ro:nope")}, state: fwinv.StateDegraded, reason: fwinv.ReasonAuthFailed, auth: "configured"},
		{name: "wrong pin", root: hi, env: map[string]string{"CREDENTIALS_DIRECTORY": good, "BP_BMC_TLS_PIN": hex.EncodeToString(make([]byte, 32))}, state: fwinv.StateDegraded, reason: fwinv.ReasonTLSVerifyFailed},
		{
			name: "override outside the Host Interface needs a CA or pin", root: hostRoot(nil),
			env:   map[string]string{"CREDENTIALS_DIRECTORY": good, "BP_BMC_ENDPOINT": srv.URL},
			state: fwinv.StateDegraded, reason: fwinv.ReasonTLSVerifyFailed,
		},
		{
			name: "override with a pin", root: hostRoot(nil),
			env:   map[string]string{"CREDENTIALS_DIRECTORY": good, "BP_BMC_ENDPOINT": srv.URL, "BP_BMC_TLS_PIN": pin},
			state: fwinv.StateAvailable, auth: "configured", components: 9,
		},
		{
			name: "override with a CA", root: hostRoot(nil),
			env:   map[string]string{"CREDENTIALS_DIRECTORY": good, "BP_BMC_ENDPOINT": srv.URL, "BP_BMC_CA_FILE": caFile},
			state: fwinv.StateAvailable, auth: "configured", components: 9,
		},
		{
			name: "override inside the Host Interface subnet", root: hi,
			env:   map[string]string{"CREDENTIALS_DIRECTORY": good, "BP_BMC_ENDPOINT": srv.URL},
			state: fwinv.StateAvailable, auth: "configured", components: 9,
		},
		{name: "unreadable CA file", root: hi, env: map[string]string{"BP_BMC_CA_FILE": badCA}, state: fwinv.StateDegraded, reason: fwinv.ReasonTLSVerifyFailed},
		{name: "bad override", root: hi, env: map[string]string{"BP_BMC_ENDPOINT": "://x"}, state: fwinv.StateDegraded, reason: fwinv.ReasonHIDown},
		{name: "override not https", root: hi, env: map[string]string{"BP_BMC_ENDPOINT": "http://127.0.0.1:1"}, state: fwinv.StateDegraded, reason: fwinv.ReasonBMCError},
		{name: "nothing listening", root: hostRoot(dmi("127.0.0.1", closedPort)), state: fwinv.StateDegraded, reason: fwinv.ReasonHIDown},
		{name: "BMC busy", root: hostRoot(dmi("127.0.0.1", busyPort)), state: fwinv.StateDegraded, reason: fwinv.ReasonBMCError},
		{name: "IPv6 link-local without its NIC", root: hostRoot(dmi("fe80::1", 443)), state: fwinv.StateDegraded, reason: fwinv.ReasonHIDown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := Collect(t.Context(), Sources{Root: tt.root, Getenv: env(tt.env)})
			st := r.Status
			if st.State != tt.state || st.Reason != tt.reason {
				t.Fatalf("status = %s/%s (%s), want %s/%s", st.State, st.Reason, st.Message, tt.state, tt.reason)
			}
			if tt.auth != "" && st.Auth != tt.auth {
				t.Errorf("Auth = %q, want %q", st.Auth, tt.auth)
			}
			if len(r.Components) != tt.components {
				t.Errorf("components = %d, want %d", len(r.Components), tt.components)
			}
			if tt.state == fwinv.StateAvailable {
				if st.Access != fwinv.AccessHostInterface || st.BMC == nil || st.BMC.TLSSPKISHA256 != pin || st.BMC.Address == "" {
					t.Errorf("status = %+v / %+v", st, st.BMC)
				}
			}
			out, _ := json.Marshal(r)
			if bytes.Contains(out, []byte(`"pw"`)) || bytes.Contains(out, []byte("just-a-password")) || bytes.Contains(out, []byte("nope")) {
				t.Errorf("report contains a credential: %s", out)
			}
		})
	}
}

func TestLocateIPv6(t *testing.T) {
	t.Parallel()
	root := hostRoot(dmi("fe80::1", 443))
	root["sys/class/net/idrac/ifindex"] = &fstest.MapFile{Data: []byte("3\n")}
	root["sys/class/net/idrac/device/uevent"] = &fstest.MapFile{Data: []byte("PRODUCT=413c/a102/0\n")}
	tgt, err := HostInterfaceLocator{Root: root}.Locate(t.Context())
	if err != nil || tgt.Endpoint != "https://[fe80::1%25idrac]" || !tgt.HostInterface {
		t.Fatalf("Locate() = %+v, %v", tgt, err)
	}
	if _, err := (HostInterfaceLocator{Root: hostRoot(dmi("0.0.0.0", 0))}).Locate(t.Context()); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("no address: %v", err)
	}
}

func TestSettingsFromEnv(t *testing.T) {
	t.Parallel()
	s, err := SettingsFromEnv(env(map[string]string{"BP_BMC_TLS_PIN": " " + hex.EncodeToString(make([]byte, 32)) + " ", "BP_BMC_ACCESS": "host-interface"}))
	if err != nil || s.Access != AccessHostInterface || len(s.Pin) != 64 {
		t.Errorf("SettingsFromEnv() = %+v, %v", s, err)
	}
	if s, _ := SettingsFromEnv(env(nil)); s.Access != AccessAuto {
		t.Errorf("default access = %q", s.Access)
	}
}
