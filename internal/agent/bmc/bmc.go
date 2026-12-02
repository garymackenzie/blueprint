// Package bmc is the node agent's BMC helper (`bp-agent bmc`, ADR-0017) and
// the agent's client for it. systemd starts the helper per connection on a
// local socket, as root with no capabilities and network access only to the
// Host Interface subnets, and hands it the BMC account as a systemd
// credential. It takes no input: it locates the BMC (SMBIOS type 42),
// reads the firmware inventory over Redfish, writes one JSON report and
// exits. The credential never leaves this process.
package bmc

import (
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/hostif"
	"github.com/garymackenzie/blueprint/internal/agent/redfish"
)

// DefaultSocket is where systemd listens for the helper (bp-agent-bmc.socket).
const DefaultSocket = "/run/bp-agent-bmc.sock"

// CredentialName is the systemd credential holding "username:password"
// (ImportCredential=bp-agent.bmc: /etc/credstore/bp-agent.bmc, or
// /etc/credstore.encrypted/bp-agent.bmc made with systemd-creds).
const CredentialName = "bp-agent.bmc" //nolint:gosec // the credential's name, not a credential

// productUUID is the host's SMBIOS system UUID (root-only), used to pick
// the right system on a BMC that manages several.
const productUUID = "sys/class/dmi/id/product_uuid"

// Access modes (BP_BMC_ACCESS).
const (
	AccessAuto          = "auto"
	AccessHostInterface = "host-interface"
	AccessRelay         = "relay"
	AccessOff           = "off"
)

// Settings are the helper's settings, from the agent's environment file.
type Settings struct {
	Access   string // BP_BMC_ACCESS
	Endpoint string // BP_BMC_ENDPOINT, overrides SMBIOS
	CAFile   string // BP_BMC_CA_FILE
	Pin      string // BP_BMC_TLS_PIN, hex SHA-256 of the certificate's SPKI
}

// ErrSettings means the settings are invalid.
var ErrSettings = errors.New("invalid BMC settings")

// SettingsFromEnv reads and checks the settings.
func SettingsFromEnv(getenv func(string) string) (Settings, error) {
	s := Settings{
		Access: strings.TrimSpace(getenv("BP_BMC_ACCESS")), Endpoint: strings.TrimSpace(getenv("BP_BMC_ENDPOINT")),
		CAFile: strings.TrimSpace(getenv("BP_BMC_CA_FILE")), Pin: strings.ToLower(strings.TrimSpace(getenv("BP_BMC_TLS_PIN"))),
	}
	switch s.Access {
	case "":
		s.Access = AccessAuto
	case AccessAuto, AccessHostInterface, AccessRelay, AccessOff:
	default:
		return s, fmt.Errorf("%w: BP_BMC_ACCESS must be auto, host-interface, relay or off, got %q", ErrSettings, s.Access)
	}
	if b, err := hex.DecodeString(s.Pin); s.Pin != "" && (err != nil || len(b) != 32) {
		return s, fmt.Errorf("%w: BP_BMC_TLS_PIN must be 64 hex digits (SHA-256 of the certificate's public key)", ErrSettings)
	}
	return s, nil
}

// Target is where the BMC's Redfish service is.
type Target struct {
	Endpoint string
	// HostInterface is true when the endpoint is on the chassis-internal
	// Host Interface link, where an unverified certificate is accepted
	// (and reported); anywhere else needs a CA or pin (ADR-0017).
	HostInterface bool
}

// Locator finds the BMC.
type Locator interface {
	Locate(ctx context.Context) (Target, error)
}

// Errors locators return.
var (
	ErrRelayNotImplemented = errors.New("reaching the BMC through the site relay is not implemented yet (P6)")
	ErrNoEndpoint          = errors.New("the Redfish host interface has no usable address")
)

// HostInterfaceLocator finds the BMC from SMBIOS type 42, or the override.
type HostInterfaceLocator struct {
	Root     fs.FS
	Endpoint string
}

// Locate implements Locator.
func (l HostInterfaceLocator) Locate(_ context.Context) (Target, error) {
	his, err := hostif.Read(l.Root)
	if l.Endpoint != "" {
		u, perr := url.Parse(l.Endpoint)
		if perr != nil {
			return Target{}, fmt.Errorf("%w: BP_BMC_ENDPOINT: %w", ErrSettings, perr)
		}
		ip := net.ParseIP(strings.SplitN(u.Hostname(), "%", 2)[0])
		return Target{Endpoint: l.Endpoint, HostInterface: ip != nil && (ip.IsLinkLocalUnicast() || inServiceNet(his, ip))}, nil
	}
	if err != nil {
		return Target{}, err
	}
	for _, hi := range his {
		for _, r := range hi.Redfish {
			zone := ""
			if r.ServiceIP != nil && r.ServiceIP.To4() == nil && r.ServiceIP.IsLinkLocalUnicast() {
				nic, err := hostif.FindNIC(l.Root, hi.Device)
				if err != nil {
					continue // an IPv6 link-local address is useless without its interface
				}
				zone = nic.Name
			}
			if ep := r.Endpoint(zone); ep != "" {
				return Target{Endpoint: ep, HostInterface: true}, nil
			}
		}
	}
	return Target{}, ErrNoEndpoint
}

func inServiceNet(his []hostif.HostInterface, ip net.IP) bool {
	for _, hi := range his {
		for _, r := range hi.Redfish {
			if n := r.ServiceNet(); n != nil && n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// RelayLocator is the site-relay path (P6): stubbed.
type RelayLocator struct{}

// Locate implements Locator.
func (RelayLocator) Locate(context.Context) (Target, error) {
	return Target{}, ErrRelayNotImplemented
}

// Sources are where the helper reads from.
type Sources struct {
	// Root is the host filesystem (os.DirFS("/")): the SMBIOS table and UUID.
	Root fs.FS
	// Getenv reads settings and CREDENTIALS_DIRECTORY.
	Getenv func(string) string
}

// Collect produces the report. It never fails: what went wrong is the
// report's status.
func Collect(ctx context.Context, src Sources) *fwinv.Report {
	set, err := SettingsFromEnv(src.Getenv)
	if err != nil {
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonBMCError, err.Error())
	}
	var loc Locator
	switch set.Access {
	case AccessOff:
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonDisabled, "BP_BMC_ACCESS=off")
	case AccessRelay:
		loc = RelayLocator{}
	default:
		loc = HostInterfaceLocator{Root: src.Root, Endpoint: set.Endpoint}
	}
	tgt, err := loc.Locate(ctx)
	switch {
	case errors.Is(err, hostif.ErrNoSMBIOS), errors.Is(err, hostif.ErrNoHostInterface):
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonNoBMC, err.Error())
	case errors.Is(err, ErrRelayNotImplemented):
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonRelayNotImpl, err.Error())
	case err != nil:
		return fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonHIDown, err.Error())
	}
	cfg := redfish.Config{Endpoint: tgt.Endpoint, PinSHA256: set.Pin}
	if set.CAFile != "" {
		pem, rerr := os.ReadFile(set.CAFile)
		pool := x509.NewCertPool()
		if rerr != nil || !pool.AppendCertsFromPEM(pem) {
			return fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonTLSVerifyFailed, "BP_BMC_CA_FILE: no certificates could be read")
		}
		cfg.RootCAs = pool
	}
	if !tgt.HostInterface && cfg.RootCAs == nil && cfg.PinSHA256 == "" {
		return fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonTLSVerifyFailed,
			"BP_BMC_ENDPOINT is outside the Host Interface: set BP_BMC_CA_FILE or BP_BMC_TLS_PIN")
	}
	auth := "none"
	user, pass, ok, err := credential(src.Getenv)
	if err != nil {
		return fwinv.NotAvailable(fwinv.StateNotAvailable, fwinv.ReasonNoCredentials, err.Error())
	}
	if ok {
		cfg.Username, cfg.Password, auth = user, pass, "configured"
	}
	report := collect(ctx, src.Root, cfg)
	report.Status.Access, report.Status.Auth = fwinv.AccessHostInterface, auth
	if report.Status.Reason == fwinv.ReasonAuthFailed && auth == "none" {
		report.Status.State, report.Status.Reason = fwinv.StateNotAvailable, fwinv.ReasonNoCredentials
		report.Status.Message = "no BMC account: provision the systemd credential " + CredentialName + " (ADR-0017)"
	}
	if report.Status.BMC == nil {
		report.Status.BMC = &fwinv.BMC{}
	}
	report.Status.BMC.Address = tgt.Endpoint
	return report
}

func collect(ctx context.Context, root fs.FS, cfg redfish.Config) *fwinv.Report {
	c, err := redfish.New(cfg)
	if err != nil {
		return fwinv.NotAvailable(fwinv.StateDegraded, fwinv.ReasonBMCError, err.Error())
	}
	defer c.Close()
	uuid, _ := fs.ReadFile(root, productUUID)
	report, err := fwinv.Collect(ctx, c, strings.TrimSpace(string(uuid)))
	if err != nil {
		report = fwinv.NotAvailable(fwinv.StateDegraded, reason(err), err.Error())
	}
	if spki := c.SPKI(); spki != "" {
		if report.Status.BMC == nil {
			report.Status.BMC = &fwinv.BMC{}
		}
		report.Status.BMC.TLSSPKISHA256 = spki
	}
	return report
}

// reason says why a collection failed.
func reason(err error) string {
	var op *net.OpError
	switch {
	case errors.Is(err, redfish.ErrUnauthorized):
		return fwinv.ReasonAuthFailed
	case errors.Is(err, redfish.ErrTLSVerify):
		return fwinv.ReasonTLSVerifyFailed
	case errors.As(err, &op) && op.Op == "dial":
		return fwinv.ReasonHIDown
	}
	return fwinv.ReasonBMCError
}

// credential reads "username:password" from the systemd credential, if
// systemd provided one. A malformed credential is an error; its contents
// are never part of the message.
func credential(getenv func(string) string) (string, string, bool, error) {
	dir := getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return "", "", false, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, CredentialName)) //nolint:gosec // systemd's credentials directory for this unit
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("reading the credential %s: %w", CredentialName, err)
	}
	user, pass, ok := strings.Cut(strings.TrimRight(string(b), "\r\n"), ":")
	if !ok || user == "" {
		return "", "", false, fmt.Errorf("the credential %s is not in the form username:password", CredentialName)
	}
	return user, pass, true, nil
}

// Serve is the helper: it writes the report to w as JSON.
func Serve(ctx context.Context, w io.Writer, src Sources) error {
	if err := json.NewEncoder(w).Encode(Collect(ctx, src)); err != nil {
		return fmt.Errorf("writing the firmware report: %w", err)
	}
	return nil
}
