import type { ReactNode } from "react";

/** Pretty JSON with light syntax colouring. Values are rendered as text
 * (never HTML): observed state is untrusted (CLAUDE.md invariant 7). */
export function JsonView({ value }: { value: unknown }) {
  return (
    <pre className="overflow-auto rounded-xl bg-ink-950/80 p-4 font-mono text-[12.5px] leading-relaxed text-slate-300 ring-1 ring-white/5">
      {render(value, 0)}
    </pre>
  );
}

function render(v: unknown, depth: number): ReactNode {
  const pad = "  ".repeat(depth + 1);
  const end = "  ".repeat(depth);
  if (v === null) return <span className="text-slate-500">null</span>;
  if (typeof v === "string") {
    const redacted = v.startsWith("[redacted");
    return <span className={redacted ? "text-amber-300" : "text-emerald-300"}>{JSON.stringify(v)}</span>;
  }
  if (typeof v === "number") return <span className="text-sky-300">{v}</span>;
  if (typeof v === "boolean") return <span className="text-violet-300">{String(v)}</span>;
  if (Array.isArray(v)) {
    if (v.length === 0) return "[]";
    return (
      <>
        {"[\n"}
        {v.map((x, i) => (
          <span key={i}>
            {pad}
            {render(x, depth + 1)}
            {i < v.length - 1 ? ",\n" : "\n"}
          </span>
        ))}
        {end}]
      </>
    );
  }
  if (typeof v === "object") {
    const entries = Object.entries(v as Record<string, unknown>);
    if (entries.length === 0) return "{}";
    return (
      <>
        {"{\n"}
        {entries.map(([k, x], i) => (
          <span key={k}>
            {pad}
            <span className="text-indigo-300">{JSON.stringify(k)}</span>: {render(x, depth + 1)}
            {i < entries.length - 1 ? ",\n" : "\n"}
          </span>
        ))}
        {end}
        {"}"}
      </>
    );
  }
  return String(v);
}
