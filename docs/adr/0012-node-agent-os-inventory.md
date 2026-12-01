# ADR-0012: Inventory the host OS by polling read-only sources, unprivileged

- **Status:** accepted (extended by ADR-0013: the privileged helper fills in the unavailable sections)
- **Date:** 2026-12-01
- **Issue/PR:** #24 (two PRs: OS drivers, node-agent wiring)
- **Plan:** §3.1, §3.4, §3.9

## In plain English

Every few minutes, the node agent looks at its machine and tells the hub what it found: which operating system and kernel it runs, which packages are installed, which snapshots exist, kernel settings, system services, the Kubernetes install, and fingerprints of important config files (never their contents). It also says whether the machine can undo a change (roll back), because that decides how risky a change is.

It only looks; it changes nothing and writes nothing to disk. It runs without special privileges, so a few things it isn't allowed to read are reported as "not available" with the reason, instead of failing.

## Context

PLAN §3.1 puts OS management behind an `OSDriver` interface, with SL Micro (transactional-update) and SLES 16 (zypper with snapper) on day 1. #24 is its read side.

Constraints:

- the node agent runs on every host, including Raspberry Pis: footprint ≤ 50 MiB / 50m, and no needless disk writes (invariant 9);
- host data is untrusted and may hold credentials (invariant 7);
- the agent's systemd unit runs it unprivileged (`DynamicUser`, empty capability set), and its header promises privileges only "one capability at a time, with a security review".

## Decision

1. **`OSDriver`** (`internal/agent/osinv`), read methods only for now: `Name()` and `Inventory(ctx)`. P4 adds apply, snapshot, rollback and reboot.
2. **Drivers, chosen from `/etc/os-release`:**

   | Driver | Systems | Rollback |
   |---|---|---|
   | `sle-micro` | SL Micro; openSUSE Leap Micro and MicroOS for labs | Possible on a read-only btrfs root (transactional-update snapshots) |
   | `sles16` | SLES 16; other zypper-based SUSE systems for labs | Possible on a btrfs root with a snapper `root` config |
   | `generic` | Anything else (Ubuntu on a Pi, say) | Not possible (reported, with the reason) |

   Rollback is decided from `/proc/mounts` and the snapper config, which the unprivileged agent can read. The current snapshot comes from the root subvolume.
3. **Polling, not watching.**
   - The inventory is collected at start-up and then every `--inventory-interval` (5 minutes by default, at least 1 minute).
   - Each collection replaces the agent's state (`observe.State.Sync`), so the existing flush loop sends only what changed.
   - A section that fails to read in one collection (rpm busy, D-Bus restarting) keeps its last-reported items instead of deleting them, so a one-off failure doesn't show at the hub as every package vanishing and coming back.
   - The tunnel connects after the first collection, so the hub's first snapshot is complete.
   - Packages are re-read only when the rpm database (including its SQLite WAL) changes, so a quiet host doesn't run rpm every 5 minutes.
4. **What is reported**, one resource per item under `node.blueprint.dev/v1alpha1`:
   - `OSRelease` (with `rollback`, `currentSnapshot`, `pendingReboot` and `unavailable`);
   - `Kernel` (command line redacted);
   - `Package`, `Snapshot`, `Sysctl` (keys set in `sysctl.d` files, with live values) and `SystemdUnit` (services, timers, sockets);
   - `ManagedFile`: **hash, mode and size only, never contents**;
   - `KubernetesDistribution` (k3s/RKE2 version and merged, redacted config) and `ContainerRuntime`, in the Kubernetes layer.
5. **Managed files** default to a short list (k3s/RKE2 config and registries, sysctl, modules-load, local systemd units, chrony) until desired state says which files are managed (P2). `--managed-paths` overrides it.
6. **Unprivileged.** The agent gets no new privileges in P1. What it can't read is reported under `unavailable` with the reason. With the shipped unit that means:
   - the snapshot list (`snapper list` needs root or snapper ACLs), so `pendingReboot` is unknown;
   - root-only files: the k3s/RKE2 `config.yaml` and its hash;
   - containerd bundled under `/var/lib/rancher`.

   Everything else is readable unprivileged: release, kernel, packages, sysctl, units, most managed files and the k3s version.
7. **Commands** run with a fixed `PATH` and `LC_ALL=C`, a 30 s timeout (with `WaitDelay`, so a child holding the pipes can't outlast it) and a 16 MiB output cap. They are fixed, read-only commands; nothing from the hub is ever executed.
8. **`bp-agent inventory`** prints the inventory as JSON, for labs, debugging and CI.

## Alternatives considered

- **Give the agent `CAP_DAC_READ_SEARCH`** (read any file). It would fill the gaps in one step, but it lets a compromised agent read every secret on the host, `/etc/shadow` included, for a modest gain in P1. Rejected for now.
- **Snapper `ALLOW_USERS` for the agent:** snapper's ACL grants create, delete and rollback, not just list. Rejected.
- **A root `ExecStartPre` that copies `snapper list` at start-up**, like the DMI serial: it would be stale after the first transactional update. Rejected.
- **Watching (inotify) instead of polling:** cheaper in theory. In practice the sources are commands and `/proc`, not files, and polling every 5 minutes, with rpm skipped when nothing changed, is already well inside the budget.

## Consequences

- The hub gets each host's OS layer and `can_rollback`, which P4's risk scoring uses (§3.4).
- A few fields are "not available" on a default install. If they're needed, an opt-in profile can grant a narrow privilege, with its own security review. Candidates: a small root helper that runs only `snapper --jsonout list`, or an ACL on the k3s config for a static agent user. The unit's header keeps that promise.
- The test fixtures follow SL Micro 6.1 and SLES 16.1 output formats. `make inventory-images` (a CI job) runs `bp-agent inventory` in the SLE BCI 16, openSUSE Tumbleweed and Ubuntu images: real os-release, rpm and package databases. transactional-update and snapper on a real SL Micro host are checked by hand (#24).
