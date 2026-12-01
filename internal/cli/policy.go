package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Tool policies (ADR-0016): bp tool-policy list / get / set / clear.

// policyAPIPath turns FLEET, FLEET/SITE or an agent (FLEET/SITE/CLUSTER,
// FLEET/SITE/CLUSTER/NODE) into the API's policy path.
func policyAPIPath(arg string) (string, error) {
	const what = "FLEET, FLEET/SITE, FLEET/SITE/CLUSTER or FLEET/SITE/CLUSTER/NODE (- for no cluster)"
	p := strings.Split(arg, "/")
	if len(p) > 4 {
		return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
	}
	for i, s := range p {
		if s == "" || (i < 2 && s == "-") {
			return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
		}
	}
	agent := len(p) > 2
	for len(p) < 4 {
		p = append(p, "-")
	}
	if agent && p[2] == "-" && p[3] == "-" {
		return "", fmt.Errorf("%w: expected %s", ErrUsage, what)
	}
	for i := range p {
		p[i] = url.PathEscape(p[i])
	}
	return "/api/v1/tool-policies/" + strings.Join(p, "/"), nil
}

type policyScopeView struct {
	Fleet   string `json:"fleet"`
	Site    string `json:"site"`
	Cluster string `json:"cluster"`
	Node    string `json:"node"`
	Level   string `json:"level"`
}

func (s policyScopeView) String() string {
	parts := []string{s.Fleet}
	if s.Site != "" {
		parts = append(parts, s.Site)
	}
	if s.Cluster != "" || s.Node != "" {
		c := s.Cluster
		if c == "" {
			c = "-"
		}
		parts = append(parts, c)
		if s.Node != "" {
			parts = append(parts, s.Node)
		}
	}
	return strings.Join(parts, "/")
}

type policyView struct {
	Scope          policyScopeView `json:"scope"`
	DisabledTools  []string        `json:"disabled_tools"`
	AllowReadWrite bool            `json:"allow_read_write"`
	UpdatedBy      string          `json:"updated_by"`
	UpdatedAt      *time.Time      `json:"updated_at"`
}

func describePolicy(disabled []string, allowRW bool) (string, string) {
	off := "none"
	if len(disabled) > 0 {
		off = strings.Join(disabled, ",")
	}
	rw := "off"
	if allowRW {
		rw = "allowed"
	}
	return off, rw
}

// policyList: bp tool-policy list [--fleet F] [-o json]
func policyList(e env, args []string) error {
	fs := flag.NewFlagSet("tool-policy list", flag.ContinueOnError)
	o := outputFlag(fs)
	fleet := fs.String("fleet", "", "")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := checkOutput(*o); err != nil {
		return err
	}
	path := "/api/v1/tool-policies"
	if *fleet != "" {
		path += "?fleet=" + url.QueryEscape(*fleet)
	}
	var resp struct {
		Policies []policyView `json:"policies"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, path, nil, &resp); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, resp)
	}
	rows := make([][]string, 0, len(resp.Policies))
	for _, p := range resp.Policies {
		off, rw := describePolicy(p.DisabledTools, p.AllowReadWrite)
		rows = append(rows, []string{p.Scope.String(), p.Scope.Level, off, rw, p.UpdatedBy, e.ago(p.UpdatedAt)})
	}
	return table(e.out, "SCOPE\tLEVEL\tTOOLS OFF\tREAD-WRITE\tBY\tCHANGED", rows)
}

type effectiveView struct {
	Policy       *policyView `json:"policy"`
	Source       string      `json:"source"`
	Version      uint64      `json:"version"`
	WriteLocked  bool        `json:"write_locked"`
	Capabilities []string    `json:"capabilities"`
}

// policyGet: bp tool-policy get AGENT [-o json]: the policy in effect.
func policyGet(e env, args []string) error {
	fs := flag.NewFlagSet("tool-policy get", flag.ContinueOnError)
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	base, err := agentAPIPath(pos[0])
	if err != nil {
		return err
	}
	var eff effectiveView
	if err = e.hub.do(e.ctx, http.MethodGet, base+"/tool-policy", nil, &eff); err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, eff)
	}
	var disabled []string
	allowRW := false
	from := "the default (read-only tools on, read-write off)"
	if eff.Policy != nil {
		disabled, allowRW = eff.Policy.DisabledTools, eff.Policy.AllowReadWrite
		from = "the " + eff.Source + " policy for " + eff.Policy.Scope.String()
	}
	off, rw := describePolicy(disabled, allowRW)
	if allowRW && eff.WriteLocked {
		rw += ", but this site locks them off (BP_MCP_NEVER_ALLOW_WRITE)"
	} else if eff.WriteLocked {
		rw += " (and locked off on this site)"
	}
	_, err = fmt.Fprintf(e.out, "In effect: %s (version %d)\nTools off: %s\nRead-write tools: %s\n", from, eff.Version, off, rw)
	return err
}

// policySet: bp tool-policy set SCOPE [--disable a,b] [--allow-write[=false]].
// A setting not given keeps its current value at SCOPE (a new policy starts
// from the default: nothing disabled, read-write off), so changing one
// setting doesn't quietly undo the other.
func policySet(e env, args []string) error {
	fs := flag.NewFlagSet("tool-policy set", flag.ContinueOnError)
	disable := fs.String("disable", "", "")
	allowWrite := fs.Bool("allow-write", false, "")
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if !given["disable"] && !given["allow-write"] {
		return fmt.Errorf("%w: give --disable (empty to enable all) and/or --allow-write", ErrUsage)
	}
	path, err := policyAPIPath(pos[0])
	if err != nil {
		return err
	}
	tools := []string{}
	allowRW := *allowWrite
	if !given["disable"] || !given["allow-write"] {
		current, found, curErr := e.currentPolicy(pos[0])
		if curErr != nil {
			return curErr
		}
		if found && !given["disable"] {
			tools = current.DisabledTools
		}
		if found && !given["allow-write"] {
			allowRW = current.AllowReadWrite
		}
	}
	if given["disable"] {
		for _, t := range strings.Split(*disable, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tools = append(tools, t)
			}
		}
	}
	var resp struct {
		Policy  policyView `json:"policy"`
		Version uint64     `json:"version"`
	}
	if err = e.hub.do(e.ctx, http.MethodPut, path, map[string]any{"disabled_tools": tools, "allow_read_write": allowRW}, &resp); err != nil {
		return err
	}
	off, rw := describePolicy(resp.Policy.DisabledTools, resp.Policy.AllowReadWrite)
	_, err = fmt.Fprintf(e.out, "Set the %s policy for %s (version %d): tools off: %s; read-write tools: %s.\nConnected agents get it now; others when they connect.\n",
		resp.Policy.Scope.Level, resp.Policy.Scope.String(), resp.Version, off, rw)
	return err
}

// currentPolicy returns the policy stored exactly at scope (FLEET,
// FLEET/SITE or an agent), if any.
func (e env) currentPolicy(scope string) (policyView, bool, error) {
	p := strings.Split(scope, "/")
	var resp struct {
		Policies []policyView `json:"policies"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/tool-policies?fleet="+url.QueryEscape(p[0]), nil, &resp); err != nil {
		return policyView{}, false, err
	}
	for len(p) < 4 {
		p = append(p, "-")
	}
	if p[1] == "-" {
		p[1] = ""
	}
	for i := 2; i < 4; i++ {
		if p[i] == "-" {
			p[i] = ""
		}
	}
	for _, pol := range resp.Policies {
		if pol.Scope.Fleet == p[0] && pol.Scope.Site == p[1] && pol.Scope.Cluster == p[2] && pol.Scope.Node == p[3] {
			return pol, true, nil
		}
	}
	return policyView{}, false, nil
}

// policyClear: bp tool-policy clear SCOPE
func policyClear(e env, args []string) error {
	fs := flag.NewFlagSet("tool-policy clear", flag.ContinueOnError)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	path, err := policyAPIPath(pos[0])
	if err != nil {
		return err
	}
	var resp struct {
		Version uint64 `json:"version"`
	}
	if err = e.hub.do(e.ctx, http.MethodDelete, path, nil, &resp); err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.out, "Cleared the policy for %s (version %d): the one above it applies now.\n", pos[0], resp.Version)
	return err
}
