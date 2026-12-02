# Desired state: revisions and Git

A fleet's **desired state** is a set of YAML files: one default for the fleet, groups of sites, and exceptions for single sites and clusters ([ADR-0020](../adr/0020-desired-state-layers-and-merge.md), [ADR-0021](../adr/0021-desired-state-authoring-format-and-schema.md); examples in [`examples/desired/`](../../examples/desired/)). The hub keeps every version as a numbered **revision** that can never be changed or deleted ([ADR-0023](../adr/0023-desired-state-revisions-and-git-sync.md)).

## Who can do what

| Role | Can |
|---|---|
| **viewer** | See revisions, diffs, held revisions and the Git sync status |
| **operator** | Push and revert revisions |
| **admin** | Everything, plus: changes that set or widen `blueprint.io/approval: never`, applying or rejecting held revisions, resolving Git conflicts, and the audit trail |

`never` lets destructive steps run with nobody approving, so only an admin may set it. That includes doing it indirectly: removing a site's override that was hiding a group's `never`, or widening a `never` group's selector.

## Change the desired state

```bash
bp desired pull --fleet retail ./retail          # the current files, and the revision they came from
$EDITOR ./retail/groups/asia-k3s.yaml
bp desired diff ./retail                         # what would change, with file and line
bp desired push ./retail -m "K3s 1.33.5 for Asian sites"
```

`push` checks the files on your machine first, then on the hub, which also renders every current site and cluster. A mistake comes back as `retail/groups/asia-k3s.yaml:12:5: kubernetes.version: ...`, and nothing is stored.

If someone else pushed since you pulled, your push is refused: run `bp desired pull` again, redo your edit and push. Nothing is ever overwritten.

## Look back, and undo

```bash
bp desired log --fleet retail                    # newest first: who, when, from where, why
bp desired show --fleet retail 41                # one revision and its files
bp desired show --fleet retail 41 --file global.yaml
bp desired diff --fleet retail 40 41             # what changed between two revisions
bp desired revert --fleet retail 40              # a new revision with revision 40's files
```

A revert is a new revision on top: history only grows. Admins can read the audit trail at `GET /api/v1/desired/{fleet}/audit`.

## Git sync (opt-in, per fleet)

The hub can keep a fleet's desired state in step with a branch of a Git repository:

- **export:** each new revision becomes a commit on the branch;
- **import:** each new commit on the branch (a merged pull request, say) becomes a revision, after exactly the same checks as `bp desired push`;
- **both:** both directions.

Off by default. Before you turn on import, read **Risks** below.

### Set it up

1. Create a token on your Git server that can read the repository (and push to the branch, for export), and put it in a Kubernetes Secret, along with an optional webhook secret and signing key:

   ```bash
   kubectl create secret generic blueprint-git --from-file=retail-token=./token --from-file=hook=./hook-secret
   ```

2. Give the hub chart the configuration and the Secret:

   ```yaml
   desiredGit:
     existingSecret: blueprint-git      # mounted at /etc/bp-hub/git
     config: |
       fleets:
         - fleet: retail
           url: https://git.example.com/ops/desired.git   # never put a token in the URL
           branch: main
           path: fleets/retail                            # where the fleet's files live; "" for the root
           direction: both                                # export | import | both
           tokenFile: /etc/bp-hub/git/retail-token
           interval: 1m
           webhookSecretFile: /etc/bp-hub/git/hook        # optional
           committer: {name: Blueprint, email: blueprint@example.com}
           # signingKeyFile: /etc/bp-hub/git/signing.asc  # optional: sign exported commits (OpenPGP)
   ```

   Without the chart, set `BP_DESIRED_GIT` to the file. The hub refuses to start if the file is wrong, for example with a token in a URL.

3. Optional: on your Git server, add a push webhook to `https://<hub>/api/v1/desired/retail/git/webhook` with the webhook secret. GitHub and Gitea sign the body; GitLab sends the secret as its token. A webhook only makes the hub check now instead of at the next interval.

The hub only reads YAML files under `path`. It skips hidden folders such as `.github/` and other files such as a README, and refuses a commit that has a symlink or a submodule there. Exported commits replace the files under `path` and leave the rest of the repository alone. The hub never force-pushes.

### Check it

```bash
bp desired git-status --fleet retail
```

| State | Means | What to do |
|---|---|---|
| `OK` | In step | Nothing |
| `INVALID` | A commit on the branch can't be imported: its problems are listed with file and line, and Blueprint keeps the previous revision | Push a fixed commit to the branch; the same commit isn't tried again |
| `AWAITING-ADMIN` | A commit sets or widens `approval: never`. It's held, because Git can't prove an admin approved it | An admin reviews it (`bp desired diff --fleet retail OLD NEW`) and runs `bp desired apply-pending --fleet retail NEW` or `reject-pending` |
| `CONFLICT` | Blueprint and Git both changed since they last matched (or, for export only, someone changed the branch) | An admin picks a side, below |
| `ERROR` | The repository couldn't be reached; it's retried every interval | Check the URL, the token and the network |

The metrics `bp_desired_git_sync_state{fleet,state}`, `bp_desired_git_import_failures_total` and `bp_desired_git_sync_errors_total` are there to alert on.

### Resolve a conflict

Nothing is merged automatically and nothing is overwritten. An admin decides:

```bash
bp desired git-resolve --fleet retail --winner blueprint   # Git gets Blueprint's files, as a new commit on top
bp desired git-resolve --fleet retail --winner git         # the branch becomes a new revision
```

With `blueprint`, Git's history is kept: the new commit replaces the content. With `git`, the branch must still pass every check. The revisions made in Blueprint since the last sync stay in the history, and you can `revert` to them.

### Risks

- **Anyone who can push to the branch can change the fleet's desired state**, with operator rights. Protect the branch in your Git server: require reviews and limit who can merge. That protection is now part of Blueprint's security.
- Edits in both places will stop sync from time to time. That's deliberate: it's safer than guessing which edit should win.
- Imported files are untrusted: they get the same limits and checks as files pushed with `bp`.
