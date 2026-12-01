// An agent's tools (ADR-0016): what it offers, and running one with a form.
import { useMutation } from "@tanstack/react-query";
import { ChevronDown, ChevronRight, Lock, Play } from "lucide-react";
import { type FormEvent, useState } from "react";
import { type AgentRef, callTool, roleAtLeast, type ToolInfo, type ToolResult, useAgentTools, useWhoami } from "../lib/api";
import { plainText } from "./AgentTools";
import { JsonView } from "./JsonView";
import { Empty, ErrorBox, Skeleton } from "./Ui";

export function ToolsPanel({ agent }: { agent: AgentRef }) {
  const tools = useAgentTools(agent);
  if (tools.error) return <ErrorBox error={tools.error} />;
  if (!tools.data) return <Skeleton className="h-40" />;
  if (tools.data.tools.length === 0) return <Empty title="No tools offered">The tool policy switches all of this agent's tools off.</Empty>;
  return (
    <div className="space-y-3">
      <p className="text-sm text-slate-400">The agent answers these over its own connection to the hub. Every call is recorded; secrets are blanked out on the site.</p>
      {tools.data.tools.map((t) => (
        <ToolCard key={t.name} agent={agent} tool={t} />
      ))}
    </div>
  );
}

type Field = { name: string; type: string; description?: string; required: boolean };

function fieldsOf(t: ToolInfo): Field[] {
  const props = t.input_schema?.properties ?? {};
  const req = new Set(t.input_schema?.required ?? []);
  return Object.entries(props).map(([name, p]) => ({ name, type: p.type ?? "string", description: p.description, required: req.has(name) }));
}

/** The form's values as tool arguments: empty fields left out, numbers and booleans typed. */
export function toArgs(fields: Field[], values: Record<string, string | boolean>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const f of fields) {
    const v = values[f.name];
    if (f.type === "boolean") {
      if (v === true) out[f.name] = true;
    } else if (typeof v === "string" && v.trim() !== "") {
      if (f.type === "integer" || f.type === "number") {
        const n = Number(v);
        if (!Number.isNaN(n)) out[f.name] = n;
      } else {
        out[f.name] = v.trim();
      }
    }
  }
  return out;
}

function ToolCard({ agent, tool }: { agent: AgentRef; tool: ToolInfo }) {
  const who = useWhoami();
  const canCall = roleAtLeast(who.data?.role, "operator");
  const [open, setOpen] = useState(false);
  const [values, setValues] = useState<Record<string, string | boolean>>({});
  const fields = fieldsOf(tool);
  const run = useMutation({ mutationFn: (args: Record<string, unknown>) => callTool(agent, tool.name, args) });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    run.mutate(toArgs(fields, values));
  };
  return (
    <div className="card overflow-hidden">
      <button type="button" onClick={() => setOpen(!open)} className="flex w-full items-start gap-3 px-5 py-4 text-left hover:bg-white/[0.02]">
        {open ? <ChevronDown className="mt-0.5 h-4 w-4 text-slate-500" /> : <ChevronRight className="mt-0.5 h-4 w-4 text-slate-500" />}
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-white">{tool.title || tool.name}</span>
            <code className="text-xs text-slate-500">{tool.name}</code>
            <span className={`rounded px-1.5 py-0.5 text-[10px] font-medium uppercase ${tool.read_only ? "bg-emerald-400/10 text-emerald-300" : "bg-amber-400/15 text-amber-200"}`}>
              {tool.read_only ? "read-only" : "read-write"}
            </span>
          </div>
          {tool.description && <p className="mt-1 text-sm text-slate-400">{tool.description}</p>}
        </div>
      </button>
      {open && (
        <form onSubmit={submit} className="space-y-3 border-t border-white/5 px-5 py-4">
          {fields.length > 0 && (
            <div className="grid gap-3 sm:grid-cols-2">
              {fields.map((f) => (
                <label key={f.name} className="block text-xs text-slate-400">
                  <span className="font-medium text-slate-300">
                    {f.name}
                    {f.required && " *"}
                  </span>
                  {f.type === "boolean" ? (
                    <input type="checkbox" className="ml-2" checked={values[f.name] === true} onChange={(e) => setValues({ ...values, [f.name]: e.target.checked })} />
                  ) : (
                    <input
                      type={f.type === "integer" || f.type === "number" ? "number" : "text"}
                      value={String(values[f.name] ?? "")}
                      onChange={(e) => setValues({ ...values, [f.name]: e.target.value })}
                      required={f.required}
                      className="mt-1 w-full rounded-lg bg-ink-950/60 px-3 py-1.5 text-sm text-white ring-1 ring-white/10 focus:outline-none focus:ring-2 focus:ring-sky-400/50"
                    />
                  )}
                  {f.description && <span className="mt-1 block text-[11px] text-slate-500">{f.description}</span>}
                </label>
              ))}
            </div>
          )}
          <div className="flex items-center gap-3">
            <button
              type="submit"
              disabled={!canCall || run.isPending}
              className="inline-flex items-center gap-1.5 rounded-lg bg-sky-500/90 px-3 py-1.5 text-sm font-medium text-white hover:bg-sky-500 disabled:cursor-not-allowed disabled:opacity-40"
            >
              {canCall ? <Play className="h-3.5 w-3.5" /> : <Lock className="h-3.5 w-3.5" />} {run.isPending ? "Asking…" : "Run"}
            </button>
            {!canCall && <span className="text-xs text-slate-500">Running a tool needs the operator role.</span>}
          </div>
          {run.error && <ErrorBox error={run.error} />}
          {run.data && <ToolAnswer result={run.data} />}
        </form>
      )}
    </div>
  );
}

function ToolAnswer({ result }: { result: ToolResult }) {
  if (result.is_error) return <div className="rounded-lg bg-amber-400/10 px-3 py-2 text-sm text-amber-200 ring-1 ring-amber-400/20">{plainText(result.text ?? "The tool failed.")}</div>;
  const lines = (result.result as { lines?: unknown } | undefined)?.lines;
  return (
    <div className="space-y-2" data-testid="tool-answer">
      <div className="text-xs text-slate-500">
        {result.text && `${plainText(result.text)} · `}answered in {result.duration_ms} ms
      </div>
      {Array.isArray(lines) ? (
        <pre className="max-h-96 overflow-auto rounded-lg bg-ink-950/80 p-3 font-mono text-[11px] text-slate-300 ring-1 ring-white/5">{lines.map((l) => plainText(String(l))).join("\n")}</pre>
      ) : (
        <JsonView value={result.result} />
      )}
    </div>
  );
}
