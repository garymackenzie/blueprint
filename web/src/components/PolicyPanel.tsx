// The tool policy in effect for an agent (ADR-0016), and, for admins,
// changing it for this agent, its site or the whole fleet.
import { useMutation, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import { Lock, ShieldAlert } from "lucide-react";
import { useEffect, useState } from "react";
import { type AgentRef, clearToolPolicy, HubError, type PolicyScope, roleAtLeast, setToolPolicy, useAgentTools, useFleetPolicies, useToolPolicy, useWhoami } from "../lib/api";
import { ago } from "../lib/time";
import { ErrorBox, Skeleton } from "./Ui";

const LEVELS: { level: PolicyScope["level"]; label: string }[] = [
  { level: "agent", label: "This agent" },
  { level: "site", label: "This site" },
  { level: "fleet", label: "The whole fleet" },
];

export function PolicyPanel({ agent }: { agent: AgentRef }) {
  const who = useWhoami();
  const eff = useToolPolicy(agent);
  const tools = useAgentTools(agent);
  if (eff.error) return <ErrorBox error={eff.error} />;
  if (!eff.data) return <Skeleton className="h-40" />;
  const e = eff.data;
  const p = e.policy;
  const from =
    e.source === "default" ? "the default: read-only tools on, read-write off" : `the ${e.source} policy, set by ${p?.updated_by ?? "an admin"} ${ago(p?.updated_at)}`;
  const disabled = p?.disabled_tools ?? [];
  // Disabled tools aren't offered, so the full list is what's offered plus what's off.
  const names = [...new Set([...(tools.data?.tools.map((t) => t.name) ?? []), ...disabled])].sort();
  return (
    <div className="space-y-4">
      <section className="card space-y-3 p-5" data-testid="policy-summary">
        <div className="text-sm text-slate-300">
          In effect: <span className="text-white">{from}</span> <span className="text-xs text-slate-500">(version {e.version})</span>
        </div>
        <div className="flex flex-wrap gap-2 text-xs">
          <span className="rounded bg-white/5 px-2 py-1 text-slate-300">Tools off: {disabled.length ? disabled.join(", ") : "none"}</span>
          <span className={clsx("rounded px-2 py-1", p?.allow_read_write ? "bg-amber-400/15 text-amber-200" : "bg-white/5 text-slate-300")}>
            Read-write tools: {p?.allow_read_write ? "allowed" : "off"}
          </span>
          {e.write_locked && (
            <span className="inline-flex items-center gap-1 rounded bg-sky-400/10 px-2 py-1 text-sky-200">
              <Lock className="h-3 w-3" /> This site locks read-write tools off
            </span>
          )}
        </div>
        {e.write_locked && p?.allow_read_write && <p className="text-xs text-slate-500">The site's lock wins: this agent offers no read-write tools whatever the policy says.</p>}
      </section>
      {roleAtLeast(who.data?.role, "admin") ? (
        <PolicyEditor agent={agent} names={names} source={e.source} />
      ) : (
        <p className="text-sm text-slate-500">Admins can change which tools agents offer.</p>
      )}
    </div>
  );
}

function ActionError({ error, level }: { error: unknown; level: string }) {
  const msg = error instanceof HubError && error.status === 404 ? `There's no ${level} policy to remove.` : error instanceof Error ? error.message : String(error);
  return <div className="rounded-lg bg-rose-500/10 px-3 py-2 text-sm text-rose-300 ring-1 ring-rose-500/20">That didn't work: {msg}</div>;
}

function PolicyEditor({ agent, names, source }: { agent: AgentRef; names: string[]; source: string }) {
  const qc = useQueryClient();
  const [level, setLevel] = useState<PolicyScope["level"]>(source === "fleet" || source === "site" ? source : "agent");
  // Edit the policy stored at the chosen level (not the one in effect, which
  // may come from another level), or start from the default if there's none.
  const stored = useFleetPolicies(agent.fleet);
  const own = stored.data?.policies.find((p) => sameScope(p.scope, agent, level));
  const [off, setOff] = useState<Set<string>>(new Set());
  const [rw, setRW] = useState(false);
  const ownKey = `${level}|${own?.disabled_tools.join(",") ?? ""}|${own?.allow_read_write ?? ""}|${stored.isSuccess}`;
  useEffect(() => {
    setOff(new Set(own?.disabled_tools ?? []));
    setRW(own?.allow_read_write ?? false);
  }, [ownKey]); // eslint-disable-line react-hooks/exhaustive-deps
  const done = () => {
    void qc.invalidateQueries({ queryKey: ["tool-policy"] });
    void qc.invalidateQueries({ queryKey: ["tool-policies"] });
    void qc.invalidateQueries({ queryKey: ["tools"] });
  };
  const save = useMutation({ mutationFn: () => setToolPolicy(agent, level, { disabled_tools: [...off].sort(), allow_read_write: rw }), onSuccess: done });
  const clear = useMutation({ mutationFn: () => clearToolPolicy(agent, level), onSuccess: done });
  const toggle = (n: string) => {
    const next = new Set(off);
    if (next.has(n)) next.delete(n);
    else next.add(n);
    setOff(next);
  };
  const all = [...new Set([...names, ...(own?.disabled_tools ?? [])])].sort();
  const label = LEVELS.find((l) => l.level === level)?.label.toLowerCase();
  return (
    <section className="card space-y-4 p-5">
      <h3 className="text-sm font-medium text-slate-200">Change the policy</h3>
      <div className="flex flex-wrap gap-2">
        {LEVELS.map((l) => (
          <button
            key={l.level}
            type="button"
            onClick={() => {
              setLevel(l.level);
              save.reset();
              clear.reset();
            }}
            className={clsx("rounded-lg px-3 py-1.5 text-sm", level === l.level ? "bg-white/10 text-white" : "text-slate-400 ring-1 ring-white/10 hover:bg-white/5")}
          >
            {l.label}
          </button>
        ))}
      </div>
      <p className="text-xs text-slate-500" data-testid="editing">
        {stored.isPending
          ? "Loading…"
          : own
            ? `Editing the ${level} policy, set by ${own.updated_by ?? "an admin"} ${ago(own.updated_at)}.`
            : `There's no ${level} policy yet: saving creates one, starting from the default.`}{" "}
        The most specific policy wins: an agent's own, else its site's, else its fleet's. Connected agents get a change within seconds.
      </p>
      <div className="grid gap-2 sm:grid-cols-2">
        {all.map((n) => (
          <label key={n} className="flex items-center gap-2 text-sm text-slate-300">
            <input type="checkbox" checked={!off.has(n)} onChange={() => toggle(n)} aria-label={`${n} on`} />
            <code>{n}</code>
          </label>
        ))}
      </div>
      <label className="flex items-start gap-2 text-sm text-slate-300">
        <input type="checkbox" checked={rw} onChange={(e) => setRW(e.target.checked)} className="mt-1" aria-label="Allow read-write tools" />
        <span>
          Allow read-write tools
          <span className="mt-0.5 flex items-center gap-1 text-xs text-slate-500">
            <ShieldAlert className="h-3 w-3" /> None exist yet; when they do, each write still needs an approved, signed plan.
          </span>
        </span>
      </label>
      <div className="flex flex-wrap items-center gap-3">
        <button type="button" onClick={() => save.mutate()} disabled={save.isPending || stored.isPending} className="rounded-lg bg-sky-500/90 px-3 py-1.5 text-sm font-medium text-white hover:bg-sky-500 disabled:opacity-40">
          {save.isPending ? "Saving…" : `Save for ${label}`}
        </button>
        <button type="button" onClick={() => clear.mutate()} disabled={clear.isPending || !own} className="rounded-lg px-3 py-1.5 text-sm text-slate-300 ring-1 ring-white/10 hover:bg-white/5 disabled:opacity-40">
          Remove the {level} policy
        </button>
        {save.isSuccess && <span className="text-xs text-emerald-300">Saved (version {save.data.version}).</span>}
        {clear.isSuccess && <span className="text-xs text-emerald-300">Removed: the policy above it applies.</span>}
      </div>
      {(save.error || clear.error) && <ActionError error={save.error ?? clear.error} level={level} />}
    </section>
  );
}

/** Whether scope is the one at level for agent. */
function sameScope(s: PolicyScope, agent: AgentRef, level: PolicyScope["level"]): boolean {
  if (s.fleet !== agent.fleet || s.level !== level) return false;
  if (level === "fleet") return true;
  if (s.site !== agent.site) return false;
  return level === "site" || ((s.cluster ?? "") === (agent.cluster ?? "") && (s.node ?? "") === (agent.node ?? ""));
}
