import { AlertTriangle, CircleHelp, Clock, Layers, ShieldAlert } from "lucide-react";
import { Link, Navigate, useParams, useSearchParams } from "react-router";
import { type CellPick, DriftHeatmap } from "../components/DriftHeatmap";
import { DriftFilters, type ParamEdit } from "../components/DriftFilters";
import { DriftRows } from "../components/DriftRows";
import { Empty, ErrorBox, Skeleton, StatCard } from "../components/Ui";
import { type FleetTotals, readFilter, useDriftFleets, useFacets, useHeatmap } from "../lib/drift";

// Drift across a fleet (#36, ADR-0027): a heatmap of layers by group or
// label, filtered through the URL.

/** /drift: the fleets this user can see; straight to the only one. */
export function DriftFleetsPage() {
  const q = useDriftFleets();
  if (q.isPending) return <Skeleton className="h-48" />;
  if (q.error) return <ErrorBox error={q.error} />;
  const fleets = q.data.fleets ?? [];
  const only = fleets.length === 1 ? fleets[0] : undefined;
  if (only) return <Navigate to={`/drift/${encodeURIComponent(only.fleet)}`} replace />;
  return (
    <div className="space-y-4">
      <h1 className="text-xl font-semibold text-white">Drift</h1>
      {fleets.length === 0 ? (
        <div className="card">
          <Empty title="No drift reports yet">Reports appear once a fleet has a desired state and its agents have sent what they see.</Empty>
        </div>
      ) : (
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
          {fleets.map((f) => (
            <Link key={f.fleet} to={`/drift/${encodeURIComponent(f.fleet)}`} className="card block p-4 transition hover:ring-1 hover:ring-sky-400/40">
              <div className="text-sm font-medium text-white">{f.fleet}</div>
              <div className="num mt-1 text-xs text-slate-400">
                {f.drifted} of {f.targets} targets drifted · {f.failedInvariants} failing invariants · {f.stale} stale
              </div>
            </Link>
          ))}
        </div>
      )}
    </div>
  );
}

function FleetStats({ t }: { t?: FleetTotals }) {
  if (!t) return null;
  return (
    <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
      <StatCard label="Drifted" value={t.drifted} sub={`of ${t.targets} targets`} icon={<Layers className="h-4 w-4" />} accent="from-amber-400 to-rose-500" />
      <StatCard label="Unknown only" value={t.unknownOnly} sub="drift Blueprint can't see" icon={<CircleHelp className="h-4 w-4" />} accent="from-slate-400 to-slate-600" />
      <StatCard label="Failing invariants" value={t.failedInvariants} sub="targets" icon={<ShieldAlert className="h-4 w-4" />} accent="from-rose-400 to-fuchsia-500" />
      <StatCard
        label="Stale"
        value={t.stale}
        sub={t.invalid ? `${t.invalid} with a desired state that doesn't render` : "agents not heard from recently"}
        icon={t.invalid ? <AlertTriangle className="h-4 w-4" /> : <Clock className="h-4 w-4" />}
      />
    </div>
  );
}

/** /drift/:fleet: the heatmap. */
export function DriftFleetPage() {
  const { fleet = "" } = useParams();
  const [sp, setSp] = useSearchParams();
  const filter = readFilter(sp);
  const by = sp.get("by") || "group";
  const fleets = useDriftFleets();
  const heatmap = useHeatmap(fleet, filter, by);
  const facets = useFacets(fleet, filter);

  const edit = (e: ParamEdit) =>
    setSp(
      (prev) => {
        const next = new URLSearchParams(prev);
        e(next);
        return next;
      },
      { replace: true },
    );
  const pick = (p: CellPick) =>
    edit((next) => {
      if (p.key && by === "group" && !next.getAll("group").includes(p.key)) next.append("group", p.key);
      if (p.key && by.startsWith("label:")) {
        const kv = `${by.slice(6)}=${p.key}`;
        if (!next.getAll("label").includes(kv)) next.append("label", kv);
      }
      next.set("layer", p.layer);
    });

  return (
    <div className="space-y-4">
      <div className="flex items-baseline gap-3">
        <h1 className="text-xl font-semibold text-white">Drift</h1>
        <span className="text-sm text-slate-400">{fleet}</span>
        {fleets.data && fleets.data.fleets.length > 1 && (
          <Link to="/drift" className="ml-auto text-xs text-slate-400 hover:text-white">
            All fleets
          </Link>
        )}
      </div>
      <FleetStats t={fleets.data?.fleets.find((f) => f.fleet === fleet)} />
      <DriftFilters filter={filter} by={by} facets={facets.data} edit={edit} />
      {heatmap.isPending ? (
        <Skeleton className="h-64" />
      ) : heatmap.error ? (
        <ErrorBox error={heatmap.error} />
      ) : heatmap.data.targets === 0 ? (
        <div className="card">
          <Empty title="No targets match">Try fewer filters, or check that this fleet has a desired state.</Empty>
        </div>
      ) : (
        <>
          <DriftHeatmap heatmap={heatmap.data} onPick={pick} />
          <DriftRows fleet={fleet} filter={filter} total={heatmap.data.targets} />
        </>
      )}
    </div>
  );
}
