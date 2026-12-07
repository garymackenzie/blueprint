import { AlertTriangle, ArrowLeft } from "lucide-react";
import type { ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router";
import { ExplainChain } from "../components/ExplainChain";
import { countBucket, HeatCell } from "../components/HeatCell";
import { Empty, ErrorBox, Skeleton } from "../components/Ui";
import { ValueDiff } from "../components/ValueDiff";
import { LAYERS } from "../lib/api";
import type { LayerSummary, TargetID } from "../lib/drift";
import { type DriftEntry, type DriftReport, useDesiredHead, useDriftHistory, useDriftReport } from "../lib/driftReport";
import { ago } from "../lib/time";

// One target's drift (#36): what was expected, what was found, and which
// desired-state file set it. Everything from the report that an agent
// sent (names, values, evidence) is rendered as text only.

const LAYER_NUMS = Object.keys(LAYERS).map(Number);

function Banner({ tone, children }: { tone: "amber" | "rose" | "slate"; children: ReactNode }) {
  const cls = { amber: "border-amber-400/30 text-amber-100", rose: "border-rose-400/30 text-rose-100", slate: "border-white/10 text-slate-300" }[tone];
  return (
    <div role="status" className={`card flex items-start gap-2 p-3 text-sm ${cls}`}>
      <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
      <div>{children}</div>
    </div>
  );
}

function LayerStrip({ layers }: { layers: LayerSummary[] }) {
  const by = new Map(layers.map((l) => [l.layer, l]));
  return (
    <div className="grid grid-cols-3 gap-2 sm:grid-cols-6" aria-label="Drift by layer">
      {LAYER_NUMS.map((n) => {
        const l = by.get(n);
        const items = l ? l.drifted + l.missing + l.unexpected : 0;
        return (
          <div key={n}>
            <div className="mb-1 text-[11px] uppercase tracking-wider text-slate-500">{LAYERS[n]}</div>
            <HeatCell
              layer={n}
              value={items}
              bucket={countBucket(items)}
              unknownOnly={!!l && items === 0 && l.unknown > 0}
              detail={l ? `${items} drifted, ${l.unknown} unknown, ${l.inSync} in sync` : "nothing checked"}
              invariantsFailed={l?.invariantsFailed}
              worstSeverity={l?.worstSeverity}
            />
          </div>
        );
      })}
    </div>
  );
}

function resourceText(e: DriftEntry): string {
  const r = e.resource;
  if (!r.kind) return r.agent;
  return `${r.kind} ${r.namespace ? `${r.namespace}/` : ""}${r.name ?? ""}`;
}

function Entries({ target, report, behind }: { target: TargetID; report: DriftReport; behind: boolean }) {
  const ownership = report.entries.some((e) => e.ownership);
  if (!report.entries.length) return <Empty title="No drift">Every item checked matches the desired state.</Empty>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full min-w-max text-left" aria-label="Drift items">
        <thead className="text-[11px] font-medium uppercase tracking-wider text-slate-500">
          <tr>
            <th className="pb-2 pr-3 font-medium">Layer</th>
            <th className="pb-2 pr-3 font-medium">State</th>
            <th className="pb-2 pr-3 font-medium">Resource</th>
            {ownership && <th className="pb-2 pr-3 font-medium">Managed by</th>}
            <th className="pb-2 pr-3 font-medium">Expected and found</th>
            <th className="pb-2 font-medium">Set by</th>
          </tr>
        </thead>
        <tbody>
          {report.entries.map((e, i) => (
            <tr key={i} className="border-t border-white/5 align-top">
              <td className="py-2 pr-3 text-xs text-slate-300">{LAYERS[e.layer] ?? e.layer}</td>
              <td className="py-2 pr-3 text-xs text-slate-200">{e.state}</td>
              <td className="max-w-xs py-2 pr-3 text-xs">
                <div className="break-all text-slate-200">{resourceText(e)}</div>
                {e.path && <div className="break-all font-mono text-slate-400">{e.path}</div>}
                {e.resource.kind && <div className="text-slate-500">{e.resource.agent}</div>}
              </td>
              {ownership && <td className="py-2 pr-3 text-xs text-slate-300">{e.ownership ?? ""}</td>}
              <td className="max-w-md py-2 pr-3">
                {e.state === "drifted" || e.state === "missing" ? (
                  <ValueDiff expected={e.expected} actual={e.actual} op={e.op} truncated={e.truncated} />
                ) : (
                  <span className="text-xs text-slate-400">{e.reason ?? ""}</span>
                )}
              </td>
              <td className="py-2">{e.setBy.scope && <ExplainChain target={target} path={e.from} setBy={e.setBy} behind={behind} />}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function History({ target }: { target: TargetID }) {
  const q = useDriftHistory(target);
  if (q.isPending) return <Skeleton className="h-24" />;
  if (q.error) return <ErrorBox error={q.error} />;
  const rows = q.data.pages.flatMap((p) => p.entries);
  if (!rows.length) return <p className="text-sm text-slate-500">No earlier reports.</p>;
  return (
    <div>
      <ul className="divide-y divide-white/5 text-sm">
        {rows.map((h) => {
          const n = h.layers.reduce((s, l) => s + l.drifted + l.missing + l.unexpected, 0);
          return (
            <li key={h.recordedAt} className="flex gap-4 py-1.5 text-slate-300">
              <span className="w-24 text-slate-500" title={h.recordedAt}>
                {ago(h.recordedAt)}
              </span>
              <span className="w-28">revision {h.revision}</span>
              <span>{h.status === "desired-invalid" ? "desired state invalid" : `${n} drifted`}</span>
            </li>
          );
        })}
      </ul>
      {q.hasNextPage && (
        <button type="button" className="mt-2 text-xs text-sky-300 hover:text-white" onClick={() => q.fetchNextPage()}>
          Older
        </button>
      )}
    </div>
  );
}

/** /drift/:fleet/:site[?cluster=]. */
export function DriftTargetPage() {
  const { fleet = "", site = "" } = useParams();
  const [sp] = useSearchParams();
  const cluster = sp.get("cluster") ?? "";
  const target: TargetID = cluster ? { fleet, site, cluster } : { fleet, site };
  const q = useDriftReport(target);
  const head = useDesiredHead(fleet);
  const name = cluster ? `${site}/${cluster}` : `${site} (machines outside a cluster)`;
  const report = q.data?.report;
  const headID = head.data?.revision?.id;
  const behind = !!report && !!headID && headID !== report.revision;
  const failed = (report?.invariants ?? []).filter((r) => r.status === "fail");
  return (
    <div className="space-y-4">
      <Link to={`/drift/${encodeURIComponent(fleet)}`} className="inline-flex items-center gap-1.5 text-sm text-slate-400 hover:text-white">
        <ArrowLeft className="h-4 w-4" /> Drift in {fleet}
      </Link>
      <h1 className="text-xl font-semibold text-white">{name}</h1>
      {q.isPending ? (
        <Skeleton className="h-48" />
      ) : q.error ? (
        <ErrorBox error={q.error} />
      ) : (
        <>
          <p className="text-xs text-slate-500">
            Changed {ago(q.data.changedAt)} · checked {ago(q.data.computedAt)}
            {report && ` · desired-state revision ${report.revision}`}
            {behind && ` (revision ${headID} is newer)`}
          </p>
          {q.data.status === "desired-invalid" && (
            <Banner tone="rose">The desired state for this target doesn't render, so nothing was compared. Fix the desired state to see drift again.</Banner>
          )}
          {report?.stale && <Banner tone="amber">An agent here hasn't been heard from recently: its part of this report is from its last data.</Banner>}
          {!!report?.truncated && <Banner tone="slate">The report lists its first items only: {report.truncated} more aren't shown.</Banner>}
          {report && (
            <div className="card space-y-4 p-4">
              <LayerStrip layers={report.layers} />
              {failed.length > 0 && (
                <ul className="space-y-1 text-xs text-rose-200" aria-label="Failed invariants">
                  {failed.map((r) => (
                    <li key={r.rule}>
                      {r.rule} ({r.severity}){r.reason ? `: ${r.reason}` : ""}
                    </li>
                  ))}
                </ul>
              )}
              <Entries target={target} report={report} behind={behind} />
            </div>
          )}
          <div className="card p-4">
            <h2 className="mb-2 text-sm font-medium text-white">History</h2>
            <History target={target} />
          </div>
        </>
      )}
    </div>
  );
}
