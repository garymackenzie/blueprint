import { useState } from "react";
import type { TargetID } from "../lib/drift";
import { type ScopeRef, useExplain } from "../lib/driftReport";
import { show } from "./ValueDiff";

// Where an expected value came from: the scope that won, and on a click
// the whole chain from the explain API (#31).

export function scopeText(s: ScopeRef): string {
  return `${s.scope}${s.file ? ` · ${s.file}${s.line ? `:${s.line}` : ""}` : ""}`;
}

export function ExplainChain({ target, path, setBy, behind }: { target: TargetID; path?: string; setBy: ScopeRef; behind: boolean }) {
  const [open, setOpen] = useState(false);
  const q = useExplain(target, path ?? "", open);
  return (
    <div className="text-xs">
      <span className="rounded-full bg-white/5 px-2 py-0.5 text-slate-300 ring-1 ring-inset ring-white/10" title="The desired-state file that set this value">
        {scopeText(setBy)}
      </span>
      {path && (
        <button type="button" className="ml-2 text-sky-300 hover:text-white" aria-expanded={open} onClick={() => setOpen(!open)}>
          {open ? "Hide chain" : "Why?"}
        </button>
      )}
      {open && (
        <div className="mt-2 space-y-1 rounded-md bg-black/20 p-2">
          {behind && <p className="text-amber-200">The desired state changed after this report: the chain is for the newest revision.</p>}
          {q.isPending ? (
            <p className="text-slate-500">Loading…</p>
          ) : q.error ? (
            <p className="text-rose-300">Couldn't explain this: {q.error.message}</p>
          ) : q.data.steps.length === 0 ? (
            <p className="text-slate-500">No file sets this path now.</p>
          ) : (
            <ol className="space-y-1">
              {q.data.steps.map((s, i) => (
                <li key={i}>
                  <span className="font-medium text-slate-200">{s.action}</span> <span className="text-slate-400">{scopeText(s)}</span>
                  {s.value !== undefined && <code className="ml-2 whitespace-pre-wrap break-all text-slate-300">{show(s.value)}</code>}
                </li>
              ))}
            </ol>
          )}
        </div>
      )}
    </div>
  );
}
