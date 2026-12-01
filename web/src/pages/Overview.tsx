import { Activity, Boxes, Database, MapPin, Search, Server } from "lucide-react";
import { useDeferredValue, useState } from "react";
import { Link } from "react-router";
import { StatusBadge, StatusDot, statusColor } from "../components/Status";
import { LiveIndicator } from "../components/Live";
import { Chip, Empty, ErrorBox, Skeleton, StatCard } from "../components/Ui";
import { WorldMap } from "../components/WorldMap";
import { type SiteStatus, useMapSites, useSites, useSummary } from "../lib/api";
import { ago, fmt, pct } from "../lib/time";

const statuses: { value: SiteStatus | ""; label: string }[] = [
  { value: "", label: "All" },
  { value: "online", label: "Online" },
  { value: "degraded", label: "Degraded" },
  { value: "offline", label: "Offline" },
  { value: "unknown", label: "Never connected" },
];

export function Overview() {
  const summary = useSummary();
  const map = useMapSites();
  const [q, setQ] = useState("");
  const [status, setStatus] = useState<SiteStatus | "">("");
  const search = useDeferredValue(q);
  const sites = useSites({ q: search, status, fleet: "" });
  const s = summary.data;
  const rows = sites.data?.pages.flatMap((p) => p.sites) ?? [];

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight text-white">Fleet</h1>
          <p className="text-sm text-slate-400">Every site, cluster and node Blueprint can see, live.</p>
        </div>
        <LiveIndicator updatedAt={summary.dataUpdatedAt} />
      </div>

      {summary.error ? (
        <ErrorBox error={summary.error} />
      ) : (
        <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
          <StatCard
            label="Sites"
            icon={<MapPin className="h-4 w-4" />}
            value={s ? fmt.format(s.sites) : <Skeleton className="h-8 w-20" />}
            sub={s && `${s.fleets} fleet${s.fleets === 1 ? "" : "s"}`}
          />
          <StatCard
            label="Agents online"
            accent="from-emerald-400 to-teal-500"
            icon={<Activity className="h-4 w-4" />}
            value={s ? `${pct(s.agents.online, s.agents.total)}%` : <Skeleton className="h-8 w-20" />}
            sub={s && `${fmt.format(s.agents.online)} of ${fmt.format(s.agents.total)} · ${s.agents.stale} stale · ${s.agents.offline} offline`}
          />
          <StatCard
            label="Clusters / nodes"
            accent="from-violet-400 to-fuchsia-500"
            icon={<Server className="h-4 w-4" />}
            value={s ? `${fmt.format(s.clusters)} / ${fmt.format(s.nodes)}` : <Skeleton className="h-8 w-28" />}
            sub="from registration"
          />
          <StatCard
            label="Observed resources"
            accent="from-amber-400 to-orange-500"
            icon={<Database className="h-4 w-4" />}
            value={s ? fmt.format(s.resources) : <Skeleton className="h-8 w-24" />}
            sub="OS, Kubernetes, storage, workloads"
          />
        </div>
      )}

      <div className="grid gap-4 lg:grid-cols-3">
        <div className="card overflow-hidden lg:col-span-2">
          <div className="flex items-center justify-between px-5 pt-4">
            <h2 className="text-sm font-medium text-slate-300">Sites by location</h2>
            <span className="text-xs text-slate-500">{map.data ? `${fmt.format(map.data.length)} placed` : ""}</span>
          </div>
          <div className="p-3">{map.data ? <WorldMap sites={map.data} /> : <Skeleton className="aspect-[2/1] w-full" />}</div>
        </div>
        <div className="card p-5">
          <h2 className="text-sm font-medium text-slate-300">Site health</h2>
          {s ? <HealthBars counts={s.sites_by_status} total={s.sites} /> : <Skeleton className="mt-4 h-40" />}
        </div>
      </div>

      <div className="card overflow-hidden">
        <div className="flex flex-wrap items-center gap-3 border-b border-white/5 px-5 py-3">
          <div className="relative min-w-56 flex-1 sm:max-w-xs">
            <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-500" />
            <input
              value={q}
              onChange={(e) => setQ(e.target.value)}
              placeholder="Search sites, fleets, labels…"
              className="w-full rounded-lg bg-ink-950/60 py-2 pl-9 pr-3 text-sm text-white ring-1 ring-white/10 placeholder:text-slate-600 focus:outline-none focus:ring-2 focus:ring-sky-400/50"
            />
          </div>
          <div className="flex flex-wrap gap-2">
            {statuses.map((st) => (
              <Chip key={st.value} active={status === st.value} onClick={() => setStatus(st.value)}>
                {st.value && <StatusDot status={st.value} />}
                {st.label}
              </Chip>
            ))}
          </div>
        </div>
        {sites.error ? (
          <div className="p-4">
            <ErrorBox error={sites.error} />
          </div>
        ) : sites.isPending ? (
          <div className="space-y-2 p-5">
            {Array.from({ length: 6 }, (_, i) => (
              <Skeleton key={i} className="h-10" />
            ))}
          </div>
        ) : rows.length === 0 ? (
          <Empty title="No sites match">Try another search, or register a machine with a token from bp token create.</Empty>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead className="text-left text-xs uppercase tracking-wider text-slate-500">
                <tr>
                  <th className="px-5 py-3 font-medium">Site</th>
                  <th className="px-3 py-3 font-medium">Status</th>
                  <th className="px-3 py-3 font-medium">Agents</th>
                  <th className="px-3 py-3 font-medium">Clusters</th>
                  <th className="px-3 py-3 font-medium">Nodes</th>
                  <th className="px-3 py-3 font-medium">Last heard</th>
                  <th className="px-5 py-3 font-medium">Labels</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {rows.map((site) => (
                  <tr key={`${site.fleet}/${site.site}`} className="transition hover:bg-white/[0.03]">
                    <td className="px-5 py-3">
                      <Link to={`/sites/${encodeURIComponent(site.fleet)}/${encodeURIComponent(site.site)}`} className="group">
                        <div className="font-medium text-white group-hover:text-sky-300">{site.site}</div>
                        <div className="text-xs text-slate-500">{site.fleet}</div>
                      </Link>
                    </td>
                    <td className="px-3 py-3">
                      <StatusBadge status={site.status} />
                    </td>
                    <td className="num px-3 py-3 text-slate-300">
                      <AgentBar online={site.agents.online} stale={site.agents.stale} offline={site.agents.offline} />
                    </td>
                    <td className="num px-3 py-3 text-slate-300">{site.clusters}</td>
                    <td className="num px-3 py-3 text-slate-300">{site.nodes}</td>
                    <td className="px-3 py-3 text-slate-400">{ago(site.last_seen)}</td>
                    <td className="px-5 py-3">
                      <div className="flex max-w-xs flex-wrap gap-1">
                        {Object.entries(site.labels)
                          .filter(([k]) => k !== "lat" && k !== "lon")
                          .slice(0, 3)
                          .map(([k, v]) => (
                            <span key={k} className="rounded-md bg-white/5 px-1.5 py-0.5 text-[11px] text-slate-400">
                              {k}={v}
                            </span>
                          ))}
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            <div className="flex items-center justify-between border-t border-white/5 px-5 py-3 text-xs text-slate-500">
              <span>{fmt.format(rows.length)} shown</span>
              {sites.hasNextPage && (
                <button
                  type="button"
                  onClick={() => sites.fetchNextPage()}
                  disabled={sites.isFetchingNextPage}
                  className="rounded-lg px-3 py-1.5 text-slate-300 ring-1 ring-white/10 hover:bg-white/5"
                >
                  {sites.isFetchingNextPage ? "Loading…" : "Load more"}
                </button>
              )}
            </div>
          </div>
        )}
      </div>
      <p className="flex items-center gap-1.5 text-xs text-slate-600">
        <Boxes className="h-3.5 w-3.5" /> Place a site on the map by giving it lat and lon labels.
      </p>
    </div>
  );
}

function AgentBar({ online, stale, offline }: { online: number; stale: number; offline: number }) {
  const total = online + stale + offline;
  if (total === 0) return <span className="text-slate-600">none</span>;
  return (
    <div className="flex items-center gap-2">
      <div className="flex h-1.5 w-16 overflow-hidden rounded-full bg-white/5">
        <div style={{ width: `${(online / total) * 100}%`, background: statusColor.online }} />
        <div style={{ width: `${(stale / total) * 100}%`, background: statusColor.stale }} />
        <div style={{ width: `${(offline / total) * 100}%`, background: statusColor.offline }} />
      </div>
      <span>
        {online}/{total}
      </span>
    </div>
  );
}

function HealthBars({ counts, total }: { counts: Record<SiteStatus, number>; total: number }) {
  const items: { key: SiteStatus; label: string }[] = [
    { key: "online", label: "Online" },
    { key: "degraded", label: "Degraded" },
    { key: "offline", label: "Offline" },
    { key: "unknown", label: "Never connected" },
  ];
  return (
    <div className="mt-5 space-y-4">
      <div className="flex h-3 overflow-hidden rounded-full bg-white/5">
        {items.map((it) => (
          <div
            key={it.key}
            className="transition-all duration-700"
            style={{ width: `${total ? (counts[it.key] / total) * 100 : 0}%`, background: statusColor[it.key] }}
          />
        ))}
      </div>
      {items.map((it) => (
        <div key={it.key} className="flex items-center justify-between text-sm">
          <span className="flex items-center gap-2 text-slate-300">
            <StatusDot status={it.key} />
            {it.label}
          </span>
          <span className="num text-slate-400">
            {fmt.format(counts[it.key] ?? 0)} <span className="text-slate-600">· {pct(counts[it.key] ?? 0, total)}%</span>
          </span>
        </div>
      ))}
    </div>
  );
}
