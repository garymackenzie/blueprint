import { Link } from "react-router";
import { LAYERS } from "../lib/api";
import { type DriftFilter, type DriftSummary, LIST_MOST, LIST_PAGE, targetPath, useDriftList } from "../lib/drift";
import { ago, fmt } from "../lib/time";
import { countBucket, HeatCell } from "./HeatCell";
import { Empty, ErrorBox, Skeleton } from "./Ui";

// The fleet's targets under the heatmap (ADR-0027): most drift first, a
// page at a time, up to LIST_MOST rows; past that the filter should narrow.

const LAYER_NUMS = Object.keys(LAYERS).map(Number);

function targetName(s: DriftSummary): string {
  return s.target.cluster ? `${s.target.site}/${s.target.cluster}` : s.target.site;
}

function Badge({ tone, children }: { tone: "amber" | "rose"; children: string }) {
  const cls = tone === "amber" ? "bg-amber-400/10 text-amber-200 ring-amber-400/30" : "bg-rose-400/10 text-rose-200 ring-rose-400/30";
  return <span className={`rounded-full px-2 py-0.5 text-[11px] font-medium ring-1 ring-inset ${cls}`}>{children}</span>;
}

function Row({ s }: { s: DriftSummary }) {
  const layers = new Map(s.layers.map((l) => [l.layer, l]));
  const name = targetName(s);
  return (
    <tr className="border-t border-white/5">
      <td className="py-1.5 pr-3">
        <Link to={targetPath(s.target)} className="text-sm text-sky-200 hover:text-white">
          {name}
        </Link>
        <span className="ml-2 inline-flex gap-1">
          {s.status === "desired-invalid" && <Badge tone="rose">desired state invalid</Badge>}
          {s.stale && <Badge tone="amber">stale</Badge>}
        </span>
      </td>
      <td className="num py-1.5 pr-3 text-right text-sm text-slate-200">{s.drifted}</td>
      <td className="num py-1.5 pr-3 text-right text-sm text-slate-400">{s.unknown}</td>
      <td className="num py-1.5 pr-3 text-right text-sm text-slate-400">{s.failedInvariants}</td>
      {LAYER_NUMS.map((n) => {
        const l = layers.get(n);
        const items = l ? l.drifted + l.missing + l.unexpected : 0;
        return (
          <td key={n} className="py-1 pr-1">
            <HeatCell
              layer={n}
              value={items}
              bucket={countBucket(items)}
              unknownOnly={!!l && items === 0 && l.unknown > 0}
              detail={`${name}, ${items} drifted${l?.unknown ? `, ${l.unknown} unknown` : ""}`}
              invariantsFailed={l?.invariantsFailed}
              worstSeverity={l?.worstSeverity}
            />
          </td>
        );
      })}
      <td className="whitespace-nowrap py-1.5 pl-2 text-right text-xs text-slate-500" title={s.changedAt}>
        {ago(s.changedAt)}
      </td>
    </tr>
  );
}

/** most is the rows loaded at most (LIST_MOST; smaller in tests). */
export function DriftRows({ fleet, filter, total, most = LIST_MOST }: { fleet: string; filter: DriftFilter; total?: number; most?: number }) {
  const q = useDriftList(fleet, filter);
  if (q.isPending) return <Skeleton className="h-48" />;
  if (q.error) return <ErrorBox error={q.error} />;
  const rows = q.data.pages.flatMap((p) => p.targets);
  if (!rows.length) {
    return (
      <div className="card">
        <Empty title="No targets match" />
      </div>
    );
  }
  const capped = rows.length >= most;
  return (
    <div className="card overflow-x-auto p-4">
      <table className="w-full min-w-max" aria-label="Targets">
        <thead className="text-left text-[11px] font-medium uppercase tracking-wider text-slate-500">
          <tr>
            <th className="pb-2 pr-3 font-medium">Target</th>
            <th className="pb-2 pr-3 text-right font-medium">Drifted</th>
            <th className="pb-2 pr-3 text-right font-medium">Unknown</th>
            <th className="pb-2 pr-3 text-right font-medium">Invariants failed</th>
            {LAYER_NUMS.map((n) => (
              <th key={n} className="pb-2 pr-1 text-center font-medium">
                {LAYERS[n]}
              </th>
            ))}
            <th className="pb-2 pl-2 text-right font-medium">Changed</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((s) => (
            <Row key={`${s.target.site}/${s.target.cluster ?? ""}`} s={s} />
          ))}
        </tbody>
      </table>
      <div className="mt-3 flex items-center gap-3 text-xs text-slate-400">
        <span>
          Showing {fmt.format(rows.length)}
          {total !== undefined && ` of ${fmt.format(total)}`} targets
        </span>
        {q.hasNextPage && !capped && (
          <button
            type="button"
            disabled={q.isFetchingNextPage}
            onClick={() => q.fetchNextPage()}
            className="rounded-lg px-3 py-1.5 text-slate-200 ring-1 ring-white/10 hover:bg-white/5 disabled:opacity-50"
          >
            {q.isFetchingNextPage ? "Loading…" : `Load ${LIST_PAGE} more`}
          </button>
        )}
        {q.hasNextPage && capped && <span>The page shows {fmt.format(most)} targets at most: narrow the filter, or use bp drift list --all.</span>}
      </div>
    </div>
  );
}
