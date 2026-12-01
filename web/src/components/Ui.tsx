import clsx from "clsx";
import type { ReactNode } from "react";

export function StatCard({ label, value, sub, icon, accent = "from-sky-400 to-indigo-500" }: {
  label: string;
  value: ReactNode;
  sub?: ReactNode;
  icon: ReactNode;
  accent?: string;
}) {
  return (
    <div className="card relative overflow-hidden p-5 animate-fade-in">
      <div className={clsx("absolute -right-6 -top-6 h-24 w-24 rounded-full bg-gradient-to-br opacity-20 blur-2xl", accent)} />
      <div className="flex items-center justify-between text-slate-400">
        <span className="text-xs font-medium uppercase tracking-wider">{label}</span>
        <span className="text-slate-500">{icon}</span>
      </div>
      <div className="num mt-3 text-3xl font-semibold text-white">{value}</div>
      {sub && <div className="mt-1 text-sm text-slate-400">{sub}</div>}
    </div>
  );
}

export function Skeleton({ className }: { className?: string }) {
  return <div className={clsx("animate-pulse rounded-lg bg-white/5", className)} />;
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="flex flex-col items-center justify-center px-6 py-16 text-center">
      <div className="text-base font-medium text-slate-200">{title}</div>
      {children && <div className="mt-2 max-w-md text-sm text-slate-400">{children}</div>}
    </div>
  );
}

export function ErrorBox({ error }: { error: unknown }) {
  const msg = error instanceof Error ? error.message : String(error);
  return <div className="card border-rose-500/20 p-4 text-sm text-rose-300">Couldn't load this: {msg}</div>;
}

export function Chip({ active, onClick, children }: { active?: boolean; onClick?: () => void; children: ReactNode }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={clsx(
        "inline-flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-medium ring-1 ring-inset transition",
        active ? "bg-sky-400/15 text-sky-200 ring-sky-400/40" : "text-slate-400 ring-white/10 hover:bg-white/5 hover:text-slate-200",
      )}
    >
      {children}
    </button>
  );
}
