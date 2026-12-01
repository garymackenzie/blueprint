import clsx from "clsx";
import type { AgentStatus, SiteStatus } from "../lib/api";

type AnyStatus = SiteStatus | AgentStatus;

const tone: Record<AnyStatus, { dot: string; chip: string; label: string }> = {
  online: { dot: "bg-emerald-400", chip: "bg-emerald-400/10 text-emerald-300 ring-emerald-400/20", label: "Online" },
  degraded: { dot: "bg-amber-400", chip: "bg-amber-400/10 text-amber-300 ring-amber-400/20", label: "Degraded" },
  stale: { dot: "bg-amber-400", chip: "bg-amber-400/10 text-amber-300 ring-amber-400/20", label: "Stale" },
  offline: { dot: "bg-rose-500", chip: "bg-rose-500/10 text-rose-300 ring-rose-500/20", label: "Offline" },
  unknown: { dot: "bg-slate-500", chip: "bg-slate-500/10 text-slate-300 ring-slate-500/20", label: "Never connected" },
};

export const statusColor: Record<AnyStatus, string> = {
  online: "#34d399",
  degraded: "#fbbf24",
  stale: "#fbbf24",
  offline: "#f43f5e",
  unknown: "#64748b",
};

export function StatusDot({ status, pulse }: { status: AnyStatus; pulse?: boolean }) {
  const t = tone[status];
  return (
    <span className="relative inline-flex h-2.5 w-2.5">
      {pulse && status !== "online" && status !== "unknown" && (
        <span className={clsx("absolute inline-flex h-full w-full animate-ping-slow rounded-full opacity-60", t.dot)} />
      )}
      <span className={clsx("relative inline-flex h-2.5 w-2.5 rounded-full", t.dot)} />
    </span>
  );
}

export function StatusBadge({ status }: { status: AnyStatus }) {
  const t = tone[status];
  return (
    <span className={clsx("inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium ring-1 ring-inset", t.chip)}>
      <StatusDot status={status} pulse />
      {t.label}
    </span>
  );
}
