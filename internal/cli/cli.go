// Package cli implements bp, the Blueprint operator CLI. cmd/bp is a thin
// wrapper around Run.
//
// Commands talk to the hub's admin API (--hub, --token) except `ca init`,
// which runs offline on an admin machine, and `desired validate|render`,
// which read local files.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/garymackenzie/blueprint/internal/version"
)

// ErrUsage marks a command-line mistake (exit code 2).
var ErrUsage = errors.New("usage")

const usage = `bp: the Blueprint operator CLI

Usage:
  bp [--hub URL] [--token TOKEN] <command> [flags]

Machine registration (ADR-0008):
  bp ca init --out DIR                      create a root and intermediate CA offline
  bp token create --fleet F [--site S]      create a registration token for an image
         [--max-uses N] [--expires-in 720h] [--description TEXT]
         [--agent-hub-url URL]              hub address machines use (default: --hub)
  bp token revoke ID                        stop a token being used
  bp registrations list [--status pending]  pending|approved|rejected|issued
  bp registrations approve ID               accept the suggested identity, or set
         [--site S] [--cluster C] [--node N]  any part of it
  bp registrations reject ID
  bp inventory import FILE.csv              header: serial,mac,fleet,site,cluster,node,site_group
  bp agents revoke --fleet F --site S       stop an agent renewing; frees its identity
         [--cluster C] [--node N]             for a replacement machine

Fleet (#27):
  bp login [--hub URL]                      save the hub and a token (asked for, not echoed)
  bp logout                                 forget them
  bp sites list [--fleet F] [--search Q]    sites with status and agent counts
         [--status online|degraded|offline|unknown] [--limit 50] [-o json]
  bp site get FLEET/SITE [-o json]          a site's agents: status, last heard, sync
  bp site label FLEET/SITE k=v [k2=]...     set labels (k2= removes one); lat= and lon=
                                            place the site on the web UI's map (admin)
  bp node inventory FLEET/SITE/NODE         what a node agent reports: OS, packages,
         [--layer os|kubernetes|N] [--kind K] [--search Q] [--limit 500] [-o json]

Agent tools (ADR-0016; AGENT is FLEET/SITE/CLUSTER, or FLEET/SITE/CLUSTER/NODE
with - for no cluster):
  bp agent tools AGENT [-o json]            the tools an agent offers
  bp agent call AGENT TOOL [key=value]...   call one (operator); log lines print as
         [--timeout 30s] [-o json]            text, other results as JSON, e.g.
                                            bp agent call retail/lyon/edge get_logs namespace=shop pod=web-1 tailLines=50
  bp audit tool-calls [--fleet F] [--site S] who called which tool, and how it went (admin)
         [--limit 50] [-o json]
  bp tool-policy list [--fleet F] [-o json] which tools agents offer, per fleet, site or agent
  bp tool-policy get AGENT [-o json]        the policy in effect for an agent, and its site lock
  bp tool-policy set SCOPE                  SCOPE is FLEET, FLEET/SITE or an AGENT (admin); the
         [--disable a,b] [--allow-write[=false]] most specific wins; a setting not given is kept
  bp tool-policy clear SCOPE                the policy above it applies again (admin)
  bp relay-trust list [-o json]             site relay trust mode per fleet (ADR-0019)
  bp relay-trust get FLEET [-o json]        a fleet's mode and its changes
  bp relay-trust set FLEET blind|trusted    trusted: cluster agent relays vouch for their site's
                                            agents instead of each authenticating end to end (admin)

Access (ADR-0014; the first admin token: bp-hub admin-token create):
  bp api-token create --name N              create an API token for a person or tool
         [--role viewer|operator|approver|admin] [--fleet F,G] [--expires-in 720h]
  bp api-token list
  bp api-token revoke ID
  bp whoami                                 who the current token belongs to

Desired state (ADR-0020, ADR-0021, ADR-0024; validate and render use local files):
  bp desired validate PATH...               parse and check YAML files or directories
  bp desired render --site S PATH...        the merged state for a site or cluster, and
         [--cluster C] [--label k=v]...       which file set each value (--label: the
                                            site's labels, for group selectors)
  bp desired explain FLEET/SITE[/CLUSTER] PATH  every scope that set, overrode, removed or
         [FILE|DIR... [--label k=v]...]       locked a value, from the hub's current revision,
         [-o json]                            or from local files when given

Desired-state revisions on the hub (ADR-0023):
  bp desired push DIR -m MESSAGE            validate, show the changes, create a revision
         [--parent N] [--dry-run]             (operator; parent: what bp desired pull saved)
  bp desired pull --fleet F DIR             write a revision's files (default: the head)
         [--revision N]
  bp desired log --fleet F [--limit 20]     the fleet's revisions, newest first [-o json]
  bp desired show --fleet F [REV]           a revision: who, why, when, its files
         [--file PATH] [-o json]              (--file prints one)
  bp desired diff --fleet F [FROM [TO]]     what changed (default: the head and its parent)
  bp desired diff DIR                       local files against the head
  bp desired revert --fleet F REV [-m MSG]  a new revision with REV's files (operator)
  bp desired pending --fleet F [--all]      revisions held for an admin (Git imports
                                              that set approval: never)
  bp desired apply-pending --fleet F REV    make a held revision the head (admin)
  bp desired reject-pending --fleet F REV   refuse it (admin)
  bp desired git-status --fleet F           opt-in Git sync: in step, stopped, held or
         [-o json]                            refused, with problems and what to do
  bp desired git-resolve --fleet F          end a conflict (admin): blueprint pushes the
         --winner blueprint|git               head's files to Git; git imports the branch

Drift (ADR-0026, ADR-0027):
  bp drift list FLEET [--layer L]           targets (a cluster, or a site's machines outside
         [--state S] [--group G]...           one), most drift first, with drift per layer
         [--label K=V]... [--stale]           F/O/K/C/P/W (firmware ... workloads); groups
         [--invalid] [--limit 50] [--all]     are any of, labels all of
         [-o json]
  bp drift show FLEET/SITE[/CLUSTER]        the target's drift report: counts per layer, each
         [--layer L] [--state S] [-o json]    item not in sync, and invariants not passing
  bp drift history FLEET/SITE[/CLUSTER]     past reports, newest first
         [--limit 20] [-o json]

Other:
  bp version

Global flags (or environment; otherwise what bp login saved):
  --hub URL      hub API address [BP_HUB_API_URL, default http://localhost:8080]
  --token TOKEN  API token [BP_API_TOKEN]
`

// env is how commands reach their inputs and outputs.
type env struct {
	ctx    context.Context
	in     io.Reader
	out    io.Writer
	hub    *client
	now    func() time.Time
	getenv func(string) string
	// hubFromFlag says whether --hub or BP_HUB_API_URL chose the hub (not
	// the saved credentials or the default).
	hubFromFlag bool
}

// Run executes bp with args (without the program name) and returns the exit
// code: 0 success, 1 failure, 2 usage error.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	err := run(ctx, args, stdin, stdout, getenv)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		_, _ = io.WriteString(stdout, usage)
		return 0
	case errors.Is(err, ErrUsage):
		_, _ = fmt.Fprintf(stderr, "bp: %v\n\nRun 'bp help' for usage.\n", err)
		return 2
	default:
		_, _ = fmt.Fprintf(stderr, "bp: %v\n", err)
		return 1
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string) error {
	def := func(key, d string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return d
	}
	fs := flag.NewFlagSet("bp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	hub := fs.String("hub", def("BP_HUB_API_URL", ""), "")
	token := fs.String("token", def("BP_API_TOKEN", ""), "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	rest := fs.Args()
	if len(rest) == 0 || rest[0] == "help" {
		return flag.ErrHelp
	}
	hubFromFlag := *hub != ""
	base, tok := resolveHub(*hub, *token, getenv)
	e := env{
		ctx: ctx, in: stdin, out: stdout, now: time.Now, getenv: getenv, hubFromFlag: hubFromFlag,
		hub: &client{base: base, token: tok},
	}
	return dispatch(e, rest)
}

// resolveHub picks the hub and token: flags and environment win; then what
// bp login saved (its token only for the hub it was saved for); then
// localhost.
func resolveHub(hub, token string, getenv func(string) string) (string, string) {
	if saved, err := loadCredentials(getenv); err == nil {
		if hub == "" {
			hub = saved.Hub
		}
		if token == "" && strings.TrimRight(hub, "/") == strings.TrimRight(saved.Hub, "/") {
			token = saved.Token
		}
	}
	if hub == "" {
		hub = "http://localhost:8080"
	}
	return strings.TrimRight(hub, "/"), token
}

func dispatch(e env, rest []string) error {
	cmd, sub := rest[0], ""
	if len(rest) > 1 {
		sub = rest[1]
	}
	switch {
	case cmd == "version" || cmd == "--version":
		_, err := fmt.Fprintln(e.out, "bp", version.Get())
		return err
	case cmd == "ca" && sub == "init":
		return caInit(e, rest[2:])
	case cmd == "token" && sub == "create":
		return tokenCreate(e, rest[2:])
	case cmd == "token" && sub == "revoke":
		return tokenRevoke(e, rest[2:])
	case cmd == "registrations" && sub == "list":
		return registrationsList(e, rest[2:])
	case cmd == "registrations" && sub == "approve":
		return registrationsDecide(e, rest[2:], true)
	case cmd == "registrations" && sub == "reject":
		return registrationsDecide(e, rest[2:], false)
	case cmd == "agents" && sub == "revoke":
		return agentsRevoke(e, rest[2:])
	case cmd == "inventory" && sub == "import":
		return inventoryImport(e, rest[2:])
	case cmd == "api-token" && sub == "create":
		return apiTokenCreate(e, rest[2:])
	case cmd == "api-token" && sub == "list":
		return apiTokenList(e, rest[2:])
	case cmd == "api-token" && sub == "revoke":
		return apiTokenRevoke(e, rest[2:])
	case cmd == "whoami":
		return whoami(e, rest[1:])
	case cmd == "login":
		return login(e, rest[1:])
	case cmd == "logout":
		return logout(e, rest[1:])
	case cmd == "agent" && sub == "tools":
		return agentTools(e, rest[2:])
	case cmd == "agent" && sub == "call":
		return agentCall(e, rest[2:])
	case cmd == "tool-policy" && sub == "list":
		return policyList(e, rest[2:])
	case cmd == "tool-policy" && sub == "get":
		return policyGet(e, rest[2:])
	case cmd == "tool-policy" && sub == "set":
		return policySet(e, rest[2:])
	case cmd == "tool-policy" && sub == "clear":
		return policyClear(e, rest[2:])
	case cmd == "relay-trust":
		return relayTrust(e, sub, rest)
	case cmd == "audit" && sub == "tool-calls":
		return auditToolCalls(e, rest[2:])
	case cmd == "sites" && sub == "list":
		return sitesList(e, rest[2:])
	case cmd == "site" && sub == "get":
		return siteGet(e, rest[2:])
	case cmd == "site" && sub == "label":
		return siteLabel(e, rest[2:])
	case cmd == "desired":
		return desiredCmd(e, sub, rest[min(2, len(rest)):])
	case cmd == "drift":
		return driftCmd(e, sub, rest[min(2, len(rest)):])
	case cmd == "node" && sub == "inventory":
		return nodeInventory(e, rest[2:])
	default:
		return fmt.Errorf("%w: unknown command %q", ErrUsage, strings.TrimSpace(cmd+" "+sub))
	}
}

// parse parses a subcommand's flags, allowing flags after positional
// arguments (bp registrations approve ID --node n), and returns the
// positional arguments.
func parse(fs *flag.FlagSet, args []string, positional int) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUsage, err)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if positional >= 0 && len(pos) != positional { // negative: any number
		return nil, fmt.Errorf("%w: %s expects %d argument(s), got %d", ErrUsage, fs.Name(), positional, len(pos))
	}
	return pos, nil
}

func table(out io.Writer, header string, rows [][]string) error {
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(r, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}
