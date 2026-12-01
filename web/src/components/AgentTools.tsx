// Asking an agent with its read-only MCP tools (ADR-0016): pod logs and
// Kubernetes events. Results are cluster data: shown as text, never HTML.
import clsx from "clsx";
import { AlertTriangle, Pause, Play, RefreshCw, ShieldCheck } from "lucide-react";
import { useState } from "react";
import { type AgentRef, type EventsResult, type LogsResult, LIVE_MS, roleAtLeast, useToolQuery, useWhoami } from "../lib/api";
import { ago } from "../lib/time";
import { ErrorBox, Skeleton } from "./Ui";

/** Strips terminal escape sequences and other control characters (but tab) from untrusted text. */
export function plainText(s: string): string {
  return s
    .replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, "") // CSI (colours, cursor moves)
    .replace(/\x1b\][^\x07\x1b]*(\x07|\x1b\\)/g, "") // OSC (titles, clipboard)
    .replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, "");
}

/** Says why something is hidden from a role that may not ask agents. */
export function NeedsOperator({ what }: { what: string }) {
  return (
    <div className="flex items-center gap-2 rounded-lg bg-white/[0.03] px-3 py-2 text-xs text-slate-400 ring-1 ring-white/5">
      <ShieldCheck className="h-4 w-4 text-slate-500" /> {what} needs the operator role: logs and events can hold business data.
    </div>
  );
}

/** A tool's own failure (bad arguments, a pod that's gone) or a transport error. */
function ToolFailure({ error, text }: { error?: unknown; text?: string }) {
  if (error) return <ErrorBox error={error} />;
  return (
    <div className="flex items-start gap-2 rounded-lg bg-amber-400/10 px-3 py-2 text-sm text-amber-200 ring-1 ring-amber-400/20">
      <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" /> {plainText(text ?? "The agent couldn't answer.")}
    </div>
  );
}

const TAILS = [100, 200, 500, 2000];

export function PodLogs({ agent, namespace, pod, containers }: { agent: AgentRef; namespace: string; pod: string; containers: string[] }) {
  const who = useWhoami();
  const allowed = roleAtLeast(who.data?.role, "operator");
  const [picked, setContainer] = useState("");
  const container = picked || containers[0] || ""; // containers arrive with the pod's details
  const [tail, setTail] = useState(200);
  const [previous, setPrevious] = useState(false);
  const [follow, setFollow] = useState(false);
  const args: Record<string, unknown> = { namespace, pod, tailLines: tail };
  if (container) args.container = container;
  if (previous) args.previous = true;
  const q = useToolQuery<LogsResult>(agent, "get_logs", args, { enabled: allowed, refreshMs: follow ? LIVE_MS : undefined });
  if (!allowed) return <NeedsOperator what="Reading logs" />;
  const data = q.data;
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2 text-xs">
        {containers.length > 1 && (
          <select value={container} onChange={(e) => setContainer(e.target.value)} aria-label="Container" className="rounded-lg bg-ink-950/60 px-2 py-1.5 text-slate-200 ring-1 ring-white/10">
            {containers.map((c) => (
              <option key={c}>{c}</option>
            ))}
          </select>
        )}
        <select value={tail} onChange={(e) => setTail(Number(e.target.value))} aria-label="Lines" className="rounded-lg bg-ink-950/60 px-2 py-1.5 text-slate-200 ring-1 ring-white/10">
          {TAILS.map((n) => (
            <option key={n} value={n}>
              last {n} lines
            </option>
          ))}
        </select>
        <label className="inline-flex items-center gap-1.5 text-slate-400">
          <input type="checkbox" checked={previous} onChange={(e) => setPrevious(e.target.checked)} /> previous container (after a crash)
        </label>
        <div className="ml-auto flex gap-2">
          <button type="button" onClick={() => setFollow(!follow)} className={clsx("inline-flex items-center gap-1 rounded-lg px-2.5 py-1.5 ring-1", follow ? "bg-emerald-400/15 text-emerald-200 ring-emerald-400/30" : "text-slate-300 ring-white/10 hover:bg-white/5")}>
            {follow ? <Pause className="h-3.5 w-3.5" /> : <Play className="h-3.5 w-3.5" />} {follow ? "Following" : "Follow"}
          </button>
          <button type="button" onClick={() => q.refetch()} aria-label="Refresh logs" className="rounded-lg px-2 py-1.5 text-slate-300 ring-1 ring-white/10 hover:bg-white/5">
            <RefreshCw className={clsx("h-3.5 w-3.5", q.isFetching && "animate-spin")} />
          </button>
        </div>
      </div>
      {q.error || data?.is_error ? (
        <ToolFailure error={q.error} text={data?.text} />
      ) : !data ? (
        <Skeleton className="h-48" />
      ) : (
        <>
          <pre className="max-h-[28rem] overflow-auto rounded-lg bg-ink-950/80 p-3 font-mono text-[11px] leading-relaxed text-slate-300 ring-1 ring-white/5" data-testid="log-lines">
            {(data.result?.lines ?? []).map((l) => plainText(l)).join("\n") || "(no lines)"}
          </pre>
          <div className="flex flex-wrap gap-3 text-xs text-slate-500">
            <span>{data.result?.lines.length ?? 0} lines</span>
            {(data.result?.redacted ?? 0) > 0 && <span className="text-amber-300/80">{data.result?.redacted} with credentials blanked out on the site</span>}
            {data.result?.truncated && <span>older lines cut to fit</span>}
            <span>answered in {data.duration_ms} ms</span>
          </div>
        </>
      )}
    </div>
  );
}

export function EventList({ agent, filter, limit = 20, compact }: { agent: AgentRef; filter: { namespace?: string; kind?: string; name?: string; type?: string }; limit?: number; compact?: boolean }) {
  const who = useWhoami();
  const allowed = roleAtLeast(who.data?.role, "operator");
  const args: Record<string, unknown> = { limit };
  for (const [k, v] of Object.entries(filter)) if (v) args[k] = v;
  // Asked once when shown, then on request: every call is an audited
  // request to the agent, so open pages don't poll.
  const q = useToolQuery<EventsResult>(agent, "get_events", args, { enabled: allowed });
  if (!allowed) return <NeedsOperator what="Seeing events" />;
  const refresh = (
    <button type="button" onClick={() => q.refetch()} aria-label="Refresh events" className="rounded-lg px-2 py-1 text-xs text-slate-400 ring-1 ring-white/10 hover:bg-white/5">
      <RefreshCw className={clsx("h-3 w-3", q.isFetching && "animate-spin")} />
    </button>
  );
  if (q.error || q.data?.is_error) return <ToolFailure error={q.error} text={q.data?.text} />;
  if (!q.data) return <Skeleton className="h-24" />;
  const events = q.data.result?.events ?? [];
  if (events.length === 0)
    return (
      <div className="flex items-center justify-between text-sm text-slate-500">
        No events. Kubernetes keeps them for about an hour. {refresh}
      </div>
    );
  return (
    <div>
      <div className="flex justify-end">{refresh}</div>
    <ul className="divide-y divide-white/5" data-testid="events">
      {events.map((e, i) => (
        <li key={i} className="flex gap-3 py-2 text-sm">
          <span className={clsx("mt-0.5 h-fit shrink-0 rounded px-1.5 py-0.5 text-[10px] font-medium uppercase", e.type === "Warning" ? "bg-amber-400/15 text-amber-200" : "bg-white/5 text-slate-400")}>{e.type || "event"}</span>
          <div className="min-w-0 flex-1">
            <div className="text-slate-200">
              <span className="font-medium">{plainText(e.reason)}</span>
              {!compact || !filter.name ? <span className="text-slate-500"> · {plainText(e.object)}</span> : null}
            </div>
            <div className="break-words text-slate-400">{plainText(e.message)}</div>
          </div>
          <div className="shrink-0 text-right text-xs text-slate-500">
            {e.count > 1 && <div>×{e.count}</div>}
            <div>{ago(e.last)}</div>
          </div>
        </li>
      ))}
    </ul>
    </div>
  );
}
