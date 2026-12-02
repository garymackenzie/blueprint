# Access and tokens

People and tools reach the hub (web UI, `bp`, scripts) with **API tokens**. A token says who it's for, what they may do (their **role**) and which **fleets** they may see.

## Roles

| Role | Can |
|---|---|
| **viewer** | See inventory and live state, in the web UI, the CLI and the API; list which tools an agent offers |
| **operator** | Everything a viewer can, plus ask agents questions with their read-only tools (pod logs, events, resources, inventory; [ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)); push and revert [desired-state](desired-state.md) revisions; later start changes (P3/P4) |
| **approver** | Everything an operator can, and later approve plans |
| **admin** | Everything, plus manage tokens, machine registration and site labels; set `blueprint.io/approval: never`, apply held revisions and resolve Git conflicts ([desired state](desired-state.md)) |

Each role includes the ones below it. Calling an agent's tool needs operator because logs can hold business data; every call is recorded in an audit trail (who, which agent, which tool, the arguments, how it went), never the results themselves.

**Fleets:** a token can be limited to some fleets, such as `lab`. It then sees only those fleets' sites, everywhere: lists, counts, the map and searches. To that token, other fleets don't exist. A token with no fleets listed sees them all.

## Choose which tools agents offer

Agents answer questions with their tools ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)). Which tools each agent offers is set here, on the hub, by an **admin**; agents can't be talked into more. Out of the box every agent offers its read-only tools and nothing that can change anything.

A policy can be set for a whole fleet, one site, or one agent. The most specific one wins.

```bash
bp tool-policy set retail --disable get_logs          # no pod logs anywhere in the retail fleet
bp tool-policy set retail/lyon                         # ...except in Lyon: a site policy replaces the fleet's
bp tool-policy get retail/lyon/edge                    # what's in effect for one agent, and why
bp tool-policy list --fleet retail
bp tool-policy clear retail/lyon                       # back to the fleet's policy
```

- Connected agents get a change within seconds; others when they next connect.
- `set` changes only what you give: `--disable a,b` (or `--disable ""` to enable all) and/or `--allow-write` / `--allow-write=false`; the other setting keeps its value at that scope.
- `--allow-write` allows read-write tools. None exist yet: they arrive with change management, and even then every single write needs an approved, signed plan. Allowing them is logged as a warning, and every policy change is kept in a history.
- **Site lock.** A site can refuse read-write tools whatever the hub says, by setting `BP_MCP_NEVER_ALLOW_WRITE=true` on its agents (or `mcp.neverAllowWrite=true` in the Helm chart). `bp tool-policy get` shows when a site has the lock.

## Choose how site relays work

At each site one agent relays the others' connections to the hub ([ADR-0019](../adr/0019-site-relay.md)). By default the relay is **blind**: every machine keeps its own end-to-end encrypted, authenticated connection inside it, and a hacked relay can only drop traffic. A fleet admin can make a fleet's relays **trusted** instead: the cluster agent checks each machine's certificate and speaks for it, which saves the hub memory and CPU per machine, but a hacked cluster agent could then pretend to be any machine at its site.

```bash
bp relay-trust get retail              # blind (the default) or trusted, and who changed it when
bp relay-trust set retail trusted      # admin of the fleet; every change is recorded
bp relay-trust set retail blind
```

Only a cluster agent can be a trusted relay: while a node agent relays (Kubernetes is down) the site is blind. The hub still refuses banned machines, and signed write instructions are still checked by the machine they are for. The web UI shows each site's mode, and marks machines a relay vouched for. With several hub replicas, trusted mode needs NATS (the hub refuses it otherwise).

## Get the first admin token

The first admin token is made on the hub itself, because nobody can sign in yet.

**Kubernetes** (Helm chart; the hub container already knows its database):

```bash
kubectl exec deploy/hub-blueprint-hub -- /usr/local/bin/app admin-token create --name gary   # add -n <namespace> if needed
```

**Docker Compose** (the lab stack):

```bash
docker compose -f deploy/compose/compose.yaml exec hub /usr/local/bin/app admin-token create --name gary
```

**Anywhere with the `bp-hub` binary and the database URL** (this also works before the hub has ever started):

```console
$ bp-hub admin-token create --database-url "postgres://…" --name gary
Created admin token eb141d673eda7684 for "gary". It is shown once; store it safely:
bpt_eb141d673eda7684.9fQ…
```

Options: `--role` (default `admin`), `--fleet edge,lab`, `--expires-in 720h`. Names may contain letters, digits, spaces and `. _ @ -`.

Store the token in a password manager, then sign in with it: `bp login --hub …`, or paste it into the web UI.

## Give a colleague access

```console
$ bp api-token create --name "ana viewer" --role viewer --fleet lab --expires-in 720h
API token 216f97306de2464e for "ana viewer": viewer, fleets: lab (expires: 2026-12-31T17:42:56Z)

Shown once. Treat it like a password.

  bpt_216f97306de2464e.…

Use it with: bp login --hub https://hub.example.com   (or BP_API_TOKEN, or the web UI)
Revoke with: bp api-token revoke 216f97306de2464e
```

Send the token to the person by a private channel. They paste it into the web UI and see only the `lab` fleet:

![A viewer limited to the lab fleet](../images/ui-scoped-viewer.webp)

**Good practice:**
- one token per person or tool;
- the lowest role that works;
- fleets where you can;
- an expiry for anything temporary;
- for CI and scripts, a viewer token limited to what the job reads.

## See and revoke tokens

```console
$ bp api-token list
ID                NAME        ROLE    FLEETS  STATE   LAST USED         EXPIRES           CREATED BY
216f97306de2464e  ana viewer  viewer  lab     active  -                 2026-12-31 17:42  gary
eb141d673eda7684  gary        admin   all     active  2026-12-01 17:42  -                 bp-hub admin-token

$ bp api-token revoke 216f97306de2464e
API token 216f97306de2464e revoked
```

Revoking takes effect at once, including for anyone signed in to the web UI with that token. "Last used" is updated at most once a minute.

## Rules worth knowing

- **Nobody can create a token stronger than their own.** A fleet-limited admin can only create tokens for their own fleets, and never an all-fleets token.
- **Machine registration** (registration tokens, approvals, inventory import, retiring agents) needs an **all-fleets** admin for now.
- **Revoking** API tokens needs an all-fleets admin.
- **Secrets are stored as fingerprints.** The hub keeps only a hash of each token, so a copy of the database doesn't give anyone working tokens.
- **The web UI** swaps your token for a sign-in cookie that lasts 12 hours. The cookie can't be read by scripts on the page, and other websites can't use it.

## The development token

The lab stack and `make demo` set `BP_DEV_API_TOKEN=dev-token`, a fixed all-fleets admin token. The hub logs a warning at start-up while it's set. **Never set it on a real hub:** create real tokens as above.

## Coming later

Signing in with your organisation's single sign-on (OIDC), mapping its groups to these roles and fleets. The design is in [ADR-0014](../adr/0014-hub-rbac-and-api-tokens.md).
