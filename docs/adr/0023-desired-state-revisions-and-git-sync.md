# ADR-0023: Keep desired state as immutable revisions, with opt-in two-way Git sync

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue/PR:** #30 (stacked PRs: this ADR; canonical form and diff; Postgres store; service and events; API; CLI; Git export; Git import)
- **Plan:** §3.2, §3.4, §4.3
- **Extends:** ADR-0014, ADR-0020, ADR-0021

## In plain English

Every change to a fleet's desired state is saved as a new numbered **revision** that can never be edited or deleted. It records who made it, why, when, and which revision it replaced. The fleet's **head** points at the revision in force.

- A change is checked before it is accepted. Mistakes come back with the file and line, as `bp desired validate` shows them, and a change that would make any current site fail to render is refused.
- Two people changing the same fleet at the same moment can't overwrite each other: the second change is refused and told to pull first.
- Operators can change desired state. A change that sets or widens `blueprint.io/approval: never` needs an admin, because `never` lets destructive steps run with nobody approving.
- **Git is a second, opt-in way in.** Per fleet, the hub can copy every new revision to a Git branch (export), read new commits from that branch and turn them into revisions (import), or both. Imported changes go through exactly the same checks as `bp desired push`. Git can't prove who is an admin, so an imported change that touches `never` waits for an admin to apply it in Blueprint.
- If Blueprint and Git both change before they have synced, the hub stops syncing that fleet and says so. An admin decides which side wins; nothing is merged or overwritten automatically.

## Context

#30 asks for immutable revisions with author, message, parent and timestamp; an API and CLI to list, show, diff and create them; every change audited; and optional Git export. The renderer (#31) and the drift engine (#33) read the head and react when it changes. The planner (P3) and Change Assistant (P8) may only propose changes (invariant 2).

PLAN §3.2 said Git is only ever an export, "never the way changes are delivered". **The user decided otherwise for #30:** teams already review infrastructure changes as pull requests, and they want a merged pull request to become a revision without someone running `bp desired push`. The user was told this goes against the plan, and chose it with the risks below. PLAN §3.2 now says Git is a second, opt-in path.

Constraints:

- **Invariant 1:** validation, digest, diff and the admin rule are plain deterministic code in `pkg/desired` and `internal/hub/desiredstore`.
- **Invariant 8:** every row carries its fleet. A revision holds a whole fleet's desired state; sites and clusters are inside it.
- `pkg/desired` keeps source positions only for parsed YAML; its JSON form drops them.
- The hub image is `distroless/static` with no `git` binary.
- `docs/dependencies.md`: pure Go, justified, hub only.

## Decision

### Revisions

1. **A revision stores the YAML files as pushed** (path and content, comments included), not only the parsed documents. Reading a revision parses its files again (deterministic), so `explain` keeps file and line for #31 and #36, and `bp desired pull` gets back exactly what was written. Parsed sets are cached per revision ID, since revisions never change.
2. **File contents are stored once,** keyed by SHA-256 (`desired_blobs`). A revision lists `path → blob`, the way a Git tree does. A one-line change to one file adds one blob and one list of paths.
3. **Digest** is the SHA-256 of `Set.Canonical()`: the documents sorted by scope, with sorted keys and no source positions. A comment-only change makes a new revision with the same digest, so the renderer and drift engine can skip it; their caches are keyed by digest. **Tree digest** is the SHA-256 of the sorted `(path, blob)` list; Git sync uses it to recognise identical content. A push whose files are identical to its parent's is refused (`ErrNoChange`).
4. **Linear history that only grows.** The head moves by compare-and-set on the parent, in the same transaction that inserts the revision. A stale parent is `ErrConflict` (HTTP 409) with the current head. `revert N` makes a new revision with N's files; the head never moves backwards. A trigger refuses `UPDATE` and `DELETE` on revisions, their files and the audit table. Revisions are kept forever: there is no delete API.
5. **Limits:** 8 MiB per file (as the CLI), 32 MiB and 50,000 files per revision, 4 KiB message. Paths are relative, cleaned, `.yaml` or `.yml`, with no `..`, no leading `/` and no hidden segments.
6. **Validation on write,** the same for every source: `desired.Parse` for each file; `NewSet`; every document for the fleet named in the request; then `Resolve` for every site and cluster the inventory currently knows, so lock violations and equal-priority group conflicts are refused at write time. Problems come back as `{file, line, col, path, msg}`, which the CLI prints like `bp desired validate`.
7. **The `never` rule** (PLAN §3.4, ADR-0020 §10). `ApprovalChanged(old, new)` projects each set onto the documents that set `blueprint.io/approval`: scope, value, and for a group its selector and priority. If that projection changed and the new set says `never` anywhere, the change needs admin. That covers indirect widening: removing a site's `usually` override that was hiding a group's `never`, or widening a `never` group's selector.
8. **Pending revisions** are revisions that aren't head yet: stored, immutable, listed, applied or rejected by an admin. In #30 only Git import creates them (below). P8 change requests will use the same mechanism, so there is no other proposal API now.
9. **Audit.** `desired_head_changes` records every head move and every pending decision: fleet, from, to, action (`push`, `revert`, `import`, `apply-pending`, `reject-pending`, `resolve-git`), whether admin was needed, who and which token. Refused writes are logged, not stored.
10. **Events.** After the commit, the hub publishes `{fleet, revision, parent, digest}` on core NATS `bp.desired.head.<fleet>` (namespaced like `bp.policy.changed`), or calls in-process listeners when there is no NATS. Delivery is best-effort. Consumers also read `Head` at start and periodically.

### Interfaces

`internal/hub/desiredstore` defines `Revision{ID, Fleet, Parent, Author{Name, TokenID, Kind}, Message, Created, Digest, Source, Set *desired.Set}` (the `Set` is shared and read-only), `HeadChanged`, the `Service` and its errors. Consumers declare what they read:

```go
type RevisionReader interface {
	Head(ctx context.Context, fleet string) (desiredstore.Revision, error) // ErrNotFound: no revision yet
	Get(ctx context.Context, fleet string, id desiredstore.ID) (desiredstore.Revision, error)
}
```

Postgres code lives in `internal/hub/store`, as for every other table. Git code lives in `internal/hub/gitsync`, behind a small `Repo` interface so the sync logic is tested without a network.

### Who can do what (ADR-0014 roles, fleet-scoped)

| Action | Role |
|---|---|
| Head, log, show, files, diff, pending list, Git status | viewer |
| Push, revert | operator (admin when the `never` rule applies) |
| Apply or reject a pending revision | admin |
| Resolve a Git conflict | admin |
| Configure Git sync | whoever deploys the hub (config file and Secret, not the API) |

The model never holds a token. Approver gates nothing in #30.

### Git sync (opt-in, per fleet)

11. **Configuration** is a file named by `BP_DESIRED_GIT` (Helm: a ConfigMap plus a Secret): for each fleet, the HTTPS URL, branch, path prefix, `direction` (`export`, `import` or `both`), a token file, poll interval, an optional webhook secret file, the committer identity and an optional OpenPGP signing key file. Nothing is configured by default. A URL containing credentials is refused at start-up.
12. **Client:** go-git v5, pure Go, hub only. Objects are kept in memory per fleet; nothing is checked out to disk.
13. **One sync loop per fleet**, run by whichever replica holds a Postgres advisory lock for that fleet. State lives in `desired_git_sync`: the last Git commit and revision known to be in sync, a state (`ok`, `conflict`, `awaiting-admin`, `invalid`, `error`), the last error and the problems. Every tick fetches the branch and compares two pointers: did Git move past `last_commit`, and did the head move past `last_revision`?
    - **Only the head moved (export).** Each revision on the head chain after `last_revision` becomes one commit on top of the branch, in order. The commit holds the revision's files under the prefix. Its author is the revision's author and its committer is the configured hub identity. Trailers `Blueprint-Revision`, `Blueprint-Parent`, `Blueprint-Digest` and `Blueprint-Tree` are added, and the commit is optionally signed. The push is a normal fast-forward and is **never forced**: if the remote moved meanwhile, the push is rejected and the next tick sees a conflict.
    - **Only Git moved (import).** The tip of the branch becomes **one revision**, created through the same `Service` path as a push, with parent `last_revision`. The commits in between are listed in its message (SHA, author, committer, subject; at most 20, then a count). The revision's author is the service identity `git-import` with operator rights. Its source records the commit SHA, which is also written to the audit. Importing the tip rather than replaying every commit keeps import simple. A branch tip is always a complete state, so intermediate commits that were pushed together aren't separate states anyone reviewed.
    - **Only one direction configured.** With `export`, any Git change the hub didn't make means the branch diverged: sync stops and alerts, as for a conflict. With `import`, a head change made in Blueprint isn't exported; if Git then moves too, that is a conflict.
    - **Both moved: conflict.** Sync stops in both directions for that fleet and the state shows both sides; a metric and an error log raise the alert. Nothing is merged and nothing is forced. The exception is when the tip's tree digest equals the head's: then both pointers simply advance.
14. **No loops.** The hub recognises its own commits by content, not by trusting trailers. A commit whose `Blueprint-Revision` names a revision of this fleet *and* whose files have that revision's tree digest only advances `last_commit`. A forged or edited trailer doesn't match and is imported like any other commit.
15. **The admin rule on import.** Git can't prove admin rights, so an imported change that triggers rule 7 is **held as a pending revision** (parent = the current head), and sync waits in `awaiting-admin`. An admin reviews it with `bp desired diff` and runs `bp desired apply-pending` (a compare-and-set from its parent) or `reject-pending`. If the head moves meanwhile, applying fails and sync reports a conflict. If Git moves on, the pending revision is marked superseded and the new tip is evaluated again. After a rejection, sync waits until the Git tip changes.
16. **Invalid commits.** Parse, validation and render problems are stored with file and line in the sync state, shown in the status API and counted in `bp_desired_git_import_failures_total`. The head stays where it was. The same tip is never retried; a new commit is. If the head moves while Git holds an invalid commit, that is a conflict, so an export never silently overwrites someone's broken change.
17. **Resolving a conflict** (admin, `bp desired git-resolve --fleet F --winner blueprint|git`):
    - `blueprint`: export a commit with the head's files on top of the current Git tip, so Git's history is kept and its content replaced. Both pointers then advance.
    - `git`: import the tip with the current head as its parent. The admin who resolves counts as the admin for rule 7, and validation still applies, so an invalid tip can't win. Revisions made in Blueprint since the last sync remain in history and can be reverted to.
18. **Webhook** (optional): `POST /api/v1/desired/{fleet}/git/webhook` takes no API token. It accepts a GitHub or Gitea `X-Hub-Signature-256` HMAC over the body, or a GitLab `X-Gitlab-Token`, checked in constant time against the configured secret. It only wakes that fleet's loop early. The body is never parsed, so a forged or replayed hook can only cause an extra fetch.
19. **Untrusted repository content.** Only regular files under the prefix with `.yaml` or `.yml` are read. A symlink, submodule or other special entry under the prefix fails the import. Other files under the prefix (a README) are ignored. Paths and sizes follow rule 5, and a blob's size is checked before it is read. Nothing is written to disk. Commit messages and author names are capped and stored as data only.
20. **Credentials** are read from files at each connection, held only in the go-git auth value, and never logged, stored in Postgres or returned by the API. Errors from the remote are logged with the URL only, which can't contain credentials (rule 11).

## Alternatives considered

- **Git export only (as PLAN §3.2 said):** simplest and safest, with one source of truth. The user wants merged pull requests to become revisions without an extra step.
- **Import only, Git as the single source:** the hub would lose its own API for edits, and P8's Change Assistant would have to write to Git.
- **Refuse imported `never` changes instead of holding them:** the change would have to be redone in Blueprint, and Git and Blueprint would stay apart until someone did, which shows up as a conflict. Holding it keeps the reviewed content and asks the admin for one action.
- **One revision per imported commit:** replays states nobody reviewed together and multiplies validation failures. The tip, with the commits listed, is what was merged.
- **Auto-merge or "last writer wins" on conflict:** silently loses one side's change to desired state that rolls out to real machines.
- **Trusting `Blueprint-Revision` trailers alone for loop detection:** anyone who can push to Git could hide a change from import.
- **Shelling out to `git`:** needs a `git` binary in the distroless hub image, with a larger attack surface.
- **Forge APIs (GitHub, GitLab, Gitea):** no dependency, but three adapters to maintain, and they don't work with a plain Git server.
- **Canonical JSON only, no files:** loses comments and the authoring layout, so pull and Git round trips would rewrite people's files.
- **Credentials stored in Postgres via the API:** encryption keys to manage, and a leaked database leaks them. A Kubernetes Secret is the existing pattern (the CA and TLS keys).

## Consequences and risks

- **Two ways in.** Anyone who can push to the configured branch can change desired state with operator rights, except `never`, which waits for an admin. Branch protection and required reviews in the Git forge become part of Blueprint's security. The operator guide must say so.
- **Conflicts need a person.** A team that edits in both places will see sync stop. That is deliberate; the status API, the metric and `bp desired git-status` show it.
- **The repository is untrusted input** that reaches the validator and the renderer. Limits and file-type checks bound it, and parsing is the same code as for the API.
- **go-git** joins the hub (not `bp-agent`); its size and govulncheck results are recorded in `docs/dependencies.md`.
- **Format changes:** `v1alpha1` may still change incompatibly (ADR-0021). An old revision that no longer parses can still be downloaded but not rendered. Any such change must convert every fleet's head.
- P8 change requests reuse pending revisions; P4 enforces `never` at plan time from the rendered labels.
