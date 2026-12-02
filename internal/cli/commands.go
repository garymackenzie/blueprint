package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrHub is returned when the hub refuses a request.
var ErrHub = errors.New("hub")

// HubError is the hub refusing a request: its message, and for some
// routes a code and details (the desired-state API, ADR-0023). It is
// ErrHub.
type HubError struct {
	Status   int           `json:"-"`
	Message  string        `json:"error"`
	Code     string        `json:"code"`
	Head     int64         `json:"head"`
	Scopes   []string      `json:"scopes"`
	Problems []problemJSON `json:"problems"`
}

// problemJSON is one desired-state problem as the hub reports it.
type problemJSON struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
	Path string `json:"path"`
	Msg  string `json:"msg"`
}

func (e *HubError) Error() string { return fmt.Sprintf("%v: %s", ErrHub, terminalSafe(e.Message)) }

// Is makes errors.Is(err, ErrHub) true.
func (e *HubError) Is(target error) bool { return target == ErrHub }

// client calls the hub's admin API.
type client struct {
	base, token string
	http        *http.Client
}

// do sends body (JSON, or raw bytes for a []byte) and decodes a JSON reply
// into out. Hub errors come back as ErrHub with the hub's message.
func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	hc := c.http
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("contacting hub at %s: %w", c.base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("reading hub response: %w", err)
	}
	if resp.StatusCode >= 300 {
		e := &HubError{Status: resp.StatusCode}
		if json.Unmarshal(data, e) != nil || e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusUnauthorized {
			e.Message += " (set --token or BP_API_TOKEN)"
		}
		return e
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decoding hub response: %w", err)
		}
	}
	return nil
}

func tokenCreate(e env, args []string) error {
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	fleet := fs.String("fleet", "", "")
	site := fs.String("site", "", "")
	group := fs.String("site-group", "", "")
	maxUses := fs.Int("max-uses", 0, "")
	expires := fs.String("expires-in", "", "")
	desc := fs.String("description", "", "")
	agentHub := fs.String("agent-hub-url", "", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if *fleet == "" {
		return fmt.Errorf("%w: --fleet is required", ErrUsage)
	}
	var resp struct {
		ID        string     `json:"id"`
		Token     string     `json:"token"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := e.hub.do(e.ctx, http.MethodPost, "/api/v1/registration-tokens", map[string]any{
		"fleet": *fleet, "site": *site, "site_group": *group, "max_uses": *maxUses,
		"expires_in": *expires, "description": *desc,
	}, &resp); err != nil {
		return err
	}
	machineHub := *agentHub
	if machineHub == "" {
		machineHub = e.hub.base
	}
	warning := ""
	if isLoopback(machineHub) {
		warning = fmt.Sprintf("\nWARNING: %s is this computer only; other machines can't reach it.\n"+
			"Re-run with --agent-hub-url set to an address they can reach (e.g. http://192.168.1.10:8080).\n", machineHub)
	}
	lab := ""
	if strings.HasPrefix(machineHub, "http://") && !isLoopback(machineHub) {
		lab = "  BP_ALLOW_INSECURE_HUB=true   # lab only: the hub URL is plain http, so the token travels unencrypted\n"
	}
	expiry := "never"
	if resp.ExpiresAt != nil {
		expiry = resp.ExpiresAt.Format(time.RFC3339)
	}
	_, err := fmt.Fprintf(e.out, `Registration token %s (expires: %s)

Shown once. Treat it like a password: anyone with it can ask to join fleet %q.

  %s

Give every machine built from your image these settings:

  BP_HUB_URL=%s
  BP_REGISTRATION_TOKEN=%s
%s
Each machine then registers and gets its own identity (inventory match,
approval with 'bp registrations approve', or automatically in a lab).
Revoke with: bp token revoke %s
%s`, resp.ID, expiry, *fleet, resp.Token, machineHub, resp.Token, lab, resp.ID, warning)
	return err
}

func tokenRevoke(e env, args []string) error {
	pos, err := parse(flag.NewFlagSet("token revoke", flag.ContinueOnError), args, 1)
	if err != nil {
		return err
	}
	if err = e.hub.do(e.ctx, http.MethodDelete, "/api/v1/registration-tokens/"+url.PathEscape(pos[0]), nil, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "Token %s revoked. Machines already registered are unaffected.\n", pos[0])
	return err
}

type identity struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site,omitempty"`
	Cluster string `json:"cluster,omitempty"`
	Node    string `json:"node,omitempty"`
}

// String labels each part so node and cluster identities can't be confused,
// e.g. "fleet=retail site=store-1 node=pos-01".
func (i identity) String() string {
	parts := []string{"fleet=" + i.Fleet}
	for _, p := range []struct{ k, v string }{{"site", i.Site}, {"cluster", i.Cluster}, {"node", i.Node}} {
		if p.v != "" {
			parts = append(parts, p.k+"="+p.v)
		}
	}
	return strings.Join(parts, " ")
}

func isLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type registrationView struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Reason    string    `json:"reason"`
	Mode      string    `json:"mode"`
	Identity  identity  `json:"identity"`
	CreatedAt time.Time `json:"created_at"`
	ViaRelay  string    `json:"via_relay"`
	Facts     struct {
		Serial   string   `json:"serial"`
		Hostname string   `json:"hostname"`
		MACs     []string `json:"macs"`
	} `json:"facts"`
}

func registrationsList(e env, args []string) error {
	fs := flag.NewFlagSet("registrations list", flag.ContinueOnError)
	status := fs.String("status", "pending", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	var resp struct {
		Registrations []registrationView `json:"registrations"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/registrations?status="+url.QueryEscape(*status), nil, &resp); err != nil {
		return err
	}
	if len(resp.Registrations) == 0 {
		_, err := fmt.Fprintf(e.out, "No %s registrations.\n", *status)
		return err
	}
	rows := make([][]string, 0, len(resp.Registrations))
	for _, r := range resp.Registrations {
		hw := r.Facts.Serial
		if hw == "" && len(r.Facts.MACs) > 0 {
			hw = r.Facts.MACs[0]
		}
		via := r.ViaRelay
		if via == "" {
			via = "direct"
		}
		rows = append(rows, []string{
			r.ID, r.Mode, r.Identity.String(), r.Facts.Hostname, hw, via,
			e.now().Sub(r.CreatedAt).Round(time.Minute).String(), r.Reason,
		})
	}
	return table(e.out, "ID\tMODE\tIDENTITY (SUGGESTED)\tHOSTNAME\tSERIAL/MAC\tVIA\tAGE\tREASON", rows)
}

func registrationsDecide(e env, args []string, approve bool) error {
	name := "registrations reject"
	if approve {
		name = "registrations approve"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	var id identity
	if approve {
		fs.StringVar(&id.Site, "site", "", "")
		fs.StringVar(&id.Cluster, "cluster", "", "")
		fs.StringVar(&id.Node, "node", "", "")
	}
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	path := "/api/v1/registrations/" + url.PathEscape(pos[0])
	var body any
	if approve {
		path += "/approve"
		if id != (identity{}) {
			body = id
		}
	} else {
		path += "/reject"
	}
	var resp registrationView
	if err = e.hub.do(e.ctx, http.MethodPost, path, body, &resp); err != nil {
		return err
	}
	if approve {
		_, err = fmt.Fprintf(e.out, "Approved %s (%s agent) as %s. The machine collects its certificate on its next poll.\n", resp.ID, resp.Mode, resp.Identity)
	} else {
		_, err = fmt.Fprintf(e.out, "Rejected %s.\n", resp.ID)
	}
	return err
}

func inventoryImport(e env, args []string) error {
	pos, err := parse(flag.NewFlagSet("inventory import", flag.ContinueOnError), args, 1)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(pos[0])
	if err != nil {
		return fmt.Errorf("reading inventory: %w", err)
	}
	var resp struct {
		Imported int `json:"imported"`
	}
	if err = e.hub.do(e.ctx, http.MethodPost, "/api/v1/inventory", data, &resp); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "Imported %d inventory entries. Matching machines are approved when they register.\n", resp.Imported)
	return err
}

func agentsRevoke(e env, args []string) error {
	fs := flag.NewFlagSet("agents revoke", flag.ContinueOnError)
	var id identity
	fs.StringVar(&id.Fleet, "fleet", "", "")
	fs.StringVar(&id.Site, "site", "", "")
	fs.StringVar(&id.Cluster, "cluster", "", "")
	fs.StringVar(&id.Node, "node", "", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if id.Fleet == "" || id.Site == "" || (id.Cluster == "" && id.Node == "") {
		return fmt.Errorf("%w: --fleet, --site and --node (node agent) or --cluster (cluster agent) are required", ErrUsage)
	}
	if err := e.hub.do(e.ctx, http.MethodPost, "/api/v1/agents/revoke", id, nil); err != nil {
		return err
	}
	_, err := fmt.Fprintf(e.out, "Revoked %s. It can no longer renew; a replacement machine can now be approved into this identity.\n", id)
	return err
}
