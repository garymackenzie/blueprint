package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// credentials are what bp login saves.
type credentials struct {
	Hub   string `json:"hub"`
	Token string `json:"token"`
}

// credentialsPath is $XDG_CONFIG_HOME/blueprint/credentials.json, or
// ~/.config/blueprint/credentials.json.
func credentialsPath(getenv func(string) string) (string, error) {
	dir := getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			return "", errors.New("no HOME or XDG_CONFIG_HOME to keep credentials in")
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "blueprint", "credentials.json"), nil
}

func loadCredentials(getenv func(string) string) (credentials, error) {
	var c credentials
	p, err := credentialsPath(getenv)
	if err != nil {
		return c, err
	}
	b, err := os.ReadFile(p) //nolint:gosec // the user's own config file
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("reading %s: %w", p, err)
	}
	return c, nil
}

// readSecret reads a line from in, without echo when in is a terminal.
func readSecret(in io.Reader, out io.Writer, prompt string) (string, error) {
	if _, err := io.WriteString(out, prompt); err != nil {
		return "", err
	}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		_, _ = io.WriteString(out, "\n")
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	_, _ = io.WriteString(out, "\n")
	return strings.TrimSpace(line), nil
}

// login asks for a token, checks it against the hub and saves both (0600).
func login(e env, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	token := e.hub.token
	if token == "" || !e.hubFromFlag {
		var err error
		if token, err = readSecret(e.in, e.out, "API token for "+e.hub.base+": "); err != nil {
			return fmt.Errorf("reading token: %w", err)
		}
	}
	if token == "" {
		return fmt.Errorf("%w: no token given", ErrUsage)
	}
	e.hub.token = token
	var who struct {
		Name   string   `json:"name"`
		Role   string   `json:"role"`
		Fleets []string `json:"fleets"`
	}
	if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/whoami", nil, &who); err != nil {
		return err
	}
	p, err := credentialsPath(e.getenv)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("saving credentials: %w", err)
	}
	b, _ := json.MarshalIndent(credentials{Hub: e.hub.base, Token: token}, "", "  ")
	if err = os.WriteFile(p, b, 0o600); err != nil {
		return fmt.Errorf("saving credentials: %w", err)
	}
	_, err = fmt.Fprintf(e.out, "Signed in to %s as %s (%s, fleets: %s). Saved to %s\n", e.hub.base, who.Name, who.Role, fleetsText(who.Fleets), p)
	return err
}

func logout(e env, args []string) error {
	flags := flag.NewFlagSet("logout", flag.ContinueOnError)
	if _, err := parse(flags, args, 0); err != nil {
		return err
	}
	p, err := credentialsPath(e.getenv)
	if err != nil {
		return err
	}
	if err = os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing credentials: %w", err)
	}
	_, err = fmt.Fprintln(e.out, "Signed out: credentials removed")
	return err
}

type agentCounts struct {
	Total   int `json:"total"`
	Online  int `json:"online"`
	Stale   int `json:"stale"`
	Offline int `json:"offline"`
}

type siteView struct {
	Fleet    string            `json:"fleet"`
	Site     string            `json:"site"`
	Labels   map[string]string `json:"labels"`
	Clusters int               `json:"clusters"`
	Nodes    int               `json:"nodes"`
	Agents   agentCounts       `json:"agents"`
	LastSeen *time.Time        `json:"last_seen"`
	Status   string            `json:"status"`
}

type agentView struct {
	Cluster      string     `json:"cluster"`
	Node         string     `json:"node"`
	Mode         string     `json:"mode"`
	Status       string     `json:"status"`
	LastSeen     *time.Time `json:"last_seen"`
	LastFullSync *time.Time `json:"last_full_sync"`
	Syncing      bool       `json:"syncing"`
	ResyncReason string     `json:"resync_reason"`
	Resources    int        `json:"resources"`
}

func (e env) ago(t *time.Time) string {
	if t == nil {
		return "never"
	}
	d := e.now().Sub(*t).Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func outputFlag(fs *flag.FlagSet) *string {
	o := fs.String("o", "table", "")
	fs.StringVar(o, "output", "table", "")
	return o
}

func checkOutput(o string) error {
	if o != "table" && o != "json" {
		return fmt.Errorf("%w: -o must be table or json", ErrUsage)
	}
	return nil
}

// sitesList: bp sites list [--fleet] [--search] [--status] [--limit] [-o json]
func sitesList(e env, args []string) error {
	fs := flag.NewFlagSet("sites list", flag.ContinueOnError)
	fleet := fs.String("fleet", "", "")
	search := fs.String("search", "", "")
	status := fs.String("status", "", "")
	limit := fs.Int("limit", 50, "")
	o := outputFlag(fs)
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	if err := checkOutput(*o); err != nil {
		return err
	}
	var sites []siteView
	cursor := ""
	for len(sites) < *limit {
		q := url.Values{}
		for k, v := range map[string]string{"fleet": *fleet, "q": *search, "status": *status, "cursor": cursor} {
			if v != "" {
				q.Set(k, v)
			}
		}
		q.Set("limit", strconv.Itoa(min(*limit-len(sites), 500)))
		var page struct {
			Sites []siteView `json:"sites"`
			Next  string     `json:"next"`
		}
		if err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/sites?"+q.Encode(), nil, &page); err != nil {
			return err
		}
		sites = append(sites, page.Sites...)
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if *o == "json" {
		if sites == nil {
			sites = []siteView{}
		}
		return printJSON(e.out, sites)
	}
	rows := make([][]string, 0, len(sites))
	for _, s := range sites {
		rows = append(rows, []string{
			s.Fleet, s.Site, s.Status, fmt.Sprintf("%d/%d", s.Agents.Online, s.Agents.Total),
			strconv.Itoa(s.Clusters), strconv.Itoa(s.Nodes), e.ago(s.LastSeen),
		})
	}
	return table(e.out, "FLEET\tSITE\tSTATUS\tAGENTS ONLINE\tCLUSTERS\tNODES\tLAST HEARD", rows)
}

func splitPath(arg string, parts int, what string) ([]string, error) {
	p := strings.Split(arg, "/")
	if len(p) != parts {
		return nil, fmt.Errorf("%w: expected %s", ErrUsage, what)
	}
	for _, s := range p {
		if s == "" {
			return nil, fmt.Errorf("%w: expected %s", ErrUsage, what)
		}
	}
	return p, nil
}

type siteDetail struct {
	siteView
	AgentList []agentView `json:"agent_list"`
}

func (e env) site(fleet, site string) (siteDetail, error) {
	var d siteDetail
	err := e.hub.do(e.ctx, http.MethodGet, "/api/v1/sites/"+url.PathEscape(fleet)+"/"+url.PathEscape(site), nil, &d)
	return d, err
}

// siteGet: bp site get FLEET/SITE [-o json]
func siteGet(e env, args []string) error {
	fs := flag.NewFlagSet("site get", flag.ContinueOnError)
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	p, err := splitPath(pos[0], 2, "FLEET/SITE")
	if err != nil {
		return err
	}
	d, err := e.site(p[0], p[1])
	if err != nil {
		return err
	}
	if *o == "json" {
		return printJSON(e.out, d)
	}
	labels := make([]string, 0, len(d.Labels))
	for k, v := range d.Labels {
		labels = append(labels, k+"="+v)
	}
	sort.Strings(labels)
	if _, err := fmt.Fprintf(e.out, "Site %s/%s: %s, %d/%d agents online, %d cluster(s), %d node(s), last heard %s\nLabels: %s\n\n",
		d.Fleet, d.Site, d.Status, d.Agents.Online, d.Agents.Total, d.Clusters, d.Nodes, e.ago(d.LastSeen), strings.Join(labels, " ")); err != nil {
		return err
	}
	rows := make([][]string, 0, len(d.AgentList))
	for _, a := range d.AgentList {
		sync := "ok"
		if a.Syncing {
			sync = "syncing"
			if a.ResyncReason != "" {
				sync += " (" + a.ResyncReason + ")"
			}
		}
		name := a.Node
		if a.Mode == "cluster" {
			name = a.Cluster
		}
		rows = append(rows, []string{name, a.Mode, a.Cluster, a.Status, e.ago(a.LastSeen), strconv.Itoa(a.Resources), sync})
	}
	return table(e.out, "AGENT\tMODE\tCLUSTER\tSTATUS\tLAST HEARD\tRESOURCES\tSYNC", rows)
}

var layerNames = map[string]int{"firmware": 1, "os": 2, "kubernetes": 3, "k8s": 3, "cni-csi": 4, "cni": 4, "csi": 4, "operators": 5, "workloads": 6}

var layerLabel = map[int]string{1: "firmware", 2: "os", 3: "kubernetes", 4: "cni-csi", 5: "operators", 6: "workloads"}

func parseLayer(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if n, ok := layerNames[strings.ToLower(s)]; ok {
		return n, nil
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n, nil
	}
	return 0, fmt.Errorf("%w: --layer must be firmware, os, kubernetes, cni-csi, operators, workloads or a number", ErrUsage)
}

type resourceView struct {
	Layer      int       `json:"layer"`
	APIVersion string    `json:"api_version"`
	Kind       string    `json:"kind"`
	Namespace  string    `json:"namespace"`
	Name       string    `json:"name"`
	Version    string    `json:"version"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// nodeInventory: bp node inventory FLEET/SITE/NODE [--layer] [--kind]
// [--search] [--limit] [-o json]. The node's cluster, if any, comes from
// the site.
func nodeInventory(e env, args []string) error {
	fs := flag.NewFlagSet("node inventory", flag.ContinueOnError)
	layerFlag := fs.String("layer", "", "")
	kind := fs.String("kind", "", "")
	search := fs.String("search", "", "")
	limit := fs.Int("limit", 500, "")
	o := outputFlag(fs)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if err = checkOutput(*o); err != nil {
		return err
	}
	layer, err := parseLayer(*layerFlag)
	if err != nil {
		return err
	}
	p, err := splitPath(pos[0], 3, "FLEET/SITE/NODE")
	if err != nil {
		return err
	}
	cluster, err := e.nodeCluster(p[0], p[1], p[2])
	if err != nil {
		return err
	}
	base := "/api/v1/agents/" + url.PathEscape(p[0]) + "/" + url.PathEscape(p[1]) + "/" + url.PathEscape(cluster) + "/" + url.PathEscape(p[2]) + "/resources?"
	rs, err := e.resources(base, layer, *kind, *search, *limit)
	if err != nil {
		return err
	}
	if *o == "json" {
		if rs == nil {
			rs = []resourceView{}
		}
		return printJSON(e.out, rs)
	}
	rows := make([][]string, 0, len(rs))
	for _, r := range rs {
		l := layerLabel[r.Layer]
		if l == "" {
			l = strconv.Itoa(r.Layer)
		}
		t := r.UpdatedAt
		rows = append(rows, []string{l, r.Kind, r.Name, r.Namespace, e.ago(&t)})
	}
	return table(e.out, "LAYER\tKIND\tNAME\tNAMESPACE\tCHANGED", rows)
}

// nodeCluster finds a node agent's cluster ("-" for none) from its site.
func (e env) nodeCluster(fleet, site, node string) (string, error) {
	d, err := e.site(fleet, site)
	if err != nil {
		return "", err
	}
	for _, a := range d.AgentList {
		if a.Mode == "node" && a.Node == node {
			if a.Cluster == "" {
				return "-", nil
			}
			return a.Cluster, nil
		}
	}
	return "", fmt.Errorf("%w: no node agent %q at %s/%s", ErrHub, node, fleet, site)
}

// resources fetches up to limit resources from an agent's list, page by page.
func (e env) resources(base string, layer int, kind, search string, limit int) ([]resourceView, error) {
	var rs []resourceView
	cursor := ""
	for len(rs) < limit {
		q := url.Values{}
		if layer > 0 {
			q.Set("layer", strconv.Itoa(layer))
		}
		for k, v := range map[string]string{"kind": kind, "q": search, "cursor": cursor} {
			if v != "" {
				q.Set(k, v)
			}
		}
		q.Set("limit", strconv.Itoa(min(limit-len(rs), 500)))
		var page struct {
			Resources []resourceView `json:"resources"`
			Next      string         `json:"next"`
		}
		if err := e.hub.do(e.ctx, http.MethodGet, base+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		rs = append(rs, page.Resources...)
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	return rs, nil
}

// siteLabel: bp site label FLEET/SITE key=value... (key= removes a label).
// lat and lon place the site on the web UI's map.
func siteLabel(e env, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("%w: site label expects FLEET/SITE and at least one key=value", ErrUsage)
	}
	p, err := splitPath(args[0], 2, "FLEET/SITE")
	if err != nil {
		return err
	}
	labels := map[string]string{}
	for _, kv := range args[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return fmt.Errorf("%w: labels are key=value (key= removes one), got %q", ErrUsage, kv)
		}
		labels[k] = v
	}
	var resp struct {
		Labels map[string]string `json:"labels"`
	}
	path := "/api/v1/sites/" + url.PathEscape(p[0]) + "/" + url.PathEscape(p[1]) + "/labels"
	if err = e.hub.do(e.ctx, http.MethodPatch, path, map[string]any{"labels": labels}, &resp); err != nil {
		return err
	}
	keys := make([]string, 0, len(resp.Labels))
	for k := range resp.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+resp.Labels[k])
	}
	_, err = fmt.Fprintf(e.out, "%s/%s labels: %s\n", p[0], p[1], strings.Join(out, " "))
	return err
}
