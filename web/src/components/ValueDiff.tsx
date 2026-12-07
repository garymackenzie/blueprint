import clsx from "clsx";

// Expected against actual for one drift entry. The actual value came from
// an agent: it is untrusted, so it is only ever rendered as text (React
// escapes it), never as markup.

/** Lines compared at most per side; past this the diff shows both whole. */
const MAX_DIFF_LINES = 300;

export type DiffLine = { kind: "same" | "add" | "del"; text: string };

/** A line diff of a against b by longest common subsequence. */
export function lineDiff(a: string[], b: string[]): DiffLine[] {
  const n = a.length;
  const m = b.length;
  // lcs[i][j]: the LCS length of a[i:] and b[j:].
  const lcs: number[][] = Array.from({ length: n + 1 }, () => new Array<number>(m + 1).fill(0));
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      lcs[i]![j] = a[i] === b[j] ? lcs[i + 1]![j + 1]! + 1 : Math.max(lcs[i + 1]![j]!, lcs[i]![j + 1]!);
    }
  }
  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < n && j < m) {
    if (a[i] === b[j]) {
      out.push({ kind: "same", text: a[i]! });
      i++;
      j++;
    } else if (lcs[i + 1]![j]! >= lcs[i]![j + 1]!) {
      out.push({ kind: "del", text: a[i++]! });
    } else {
      out.push({ kind: "add", text: b[j++]! });
    }
  }
  while (i < n) out.push({ kind: "del", text: a[i++]! });
  while (j < m) out.push({ kind: "add", text: b[j++]! });
  return out;
}

/** A value as text: strings as they are, the rest as JSON. */
export function show(v: unknown): string {
  if (typeof v === "string") return v;
  return JSON.stringify(v, null, 2) ?? String(v);
}

const absent = (v: unknown) => v === undefined || v === null;

const OPS: Record<string, string> = {
  equal: "equal to",
  version: "version",
  oneOf: "one of",
  containsAll: "containing all of",
  imageTag: "image tag",
};

export function ValueDiff({ expected, actual, op, truncated }: { expected?: unknown; actual?: unknown; op?: string; truncated?: boolean }) {
  const exp = absent(expected) ? "" : show(expected);
  const act = absent(actual) ? "" : show(actual);
  const multi = exp.includes("\n") || act.includes("\n");
  const cut = truncated && <p className="mt-1 text-[11px] text-slate-500">Cut at 1 KiB: the full value is on the agent.</p>;
  if (!multi) {
    return (
      <div className="text-xs">
        <div>
          <span className="text-slate-500">want {op && op !== "equal" ? `${OPS[op] ?? op} ` : ""}</span>
          {absent(expected) ? <em className="text-slate-500">absent</em> : <code className="whitespace-pre-wrap break-all text-emerald-200">{exp}</code>}
        </div>
        <div>
          <span className="text-slate-500">found </span>
          {absent(actual) ? <em className="text-slate-500">absent</em> : <code className="whitespace-pre-wrap break-all text-rose-200">{act}</code>}
        </div>
        {cut}
      </div>
    );
  }
  const a = exp ? exp.split("\n") : [];
  const b = act ? act.split("\n") : [];
  const lines: DiffLine[] =
    a.length > MAX_DIFF_LINES || b.length > MAX_DIFF_LINES
      ? [...a.map((text) => ({ kind: "del" as const, text })), ...b.map((text) => ({ kind: "add" as const, text }))]
      : lineDiff(a, b);
  return (
    <div className="text-xs">
      {op && op !== "equal" && <div className="mb-1 text-slate-500">want {OPS[op] ?? op}</div>}
      <pre className="max-h-72 overflow-auto rounded-md bg-black/30 p-2 font-mono leading-5" aria-label="Expected against found">
        {lines.map((l, k) => (
          <div
            key={k}
            className={clsx(l.kind === "del" && "bg-emerald-500/10 text-emerald-200", l.kind === "add" && "bg-rose-500/10 text-rose-200", l.kind === "same" && "text-slate-400")}
          >
            {l.kind === "del" ? "- " : l.kind === "add" ? "+ " : "  "}
            {l.text}
          </div>
        ))}
      </pre>
      <p className="mt-1 text-[11px] text-slate-500">- wanted · + found{absent(actual) ? " (absent)" : ""}</p>
      {cut}
    </div>
  );
}
