import { ArrowLeft, Cpu, Network, RefreshCw } from "lucide-react";
import { Link, useParams } from "react-router";
import { LiveIndicator } from "../components/Live";
import { PathBadge, RelayPanel } from "../components/Relay";
import { StatusBadge } from "../components/Status";
import { Empty, ErrorBox, Skeleton } from "../components/Ui";
import { WorldMap } from "../components/WorldMap";
import { type Agent, agentPath, useSite } from "../lib/api";
import { targetPath } from "../lib/drift";
import { ago, fmt } from "../lib/time";

export function SitePage() {
  const { fleet = "", site = "" } = useParams();
  const q = useSite(fleet, site);
  const d = q.data;
  return (
    <div className="space-y-6">
      <Link to="/" className="inline-flex items-center gap-1.5 text-sm text-slate-400 hover:text-white">
        <ArrowLeft className="h-4 w-4" /> Fleet
      </Link>
      {q.error ? (
        <ErrorBox error={q.error} />
      ) : !d ? (
        <Skeleton className="h-40" />
      ) : (
        <>
          <div className="flex flex-wrap items-start justify-between gap-4">
            <div>
              <div className="text-xs uppercase tracking-wider text-slate-500">{d.fleet}</div>
              <h1 className="mt-1 flex items-center gap-3 text-2xl font-semibold tracking-tight text-white">
                {d.site} <StatusBadge status={d.status} />
              </h1>
              <div className="mt-3 flex flex-wrap gap-1.5">
                {Object.entries(d.labels).map(([k, v]) => (
                  <span key={k} className="rounded-md bg-white/5 px-2 py-0.5 text-xs text-slate-400 ring-1 ring-white/5">
                    {k}={v}
                  </span>
                ))}
              </div>
              <DriftLinks fleet={d.fleet} site={d.site} agents={d.agent_list} />
              <div className="mt-3">
                <RelayPanel relay={d.relay} />
              </div>
            </div>
            <LiveIndicator updatedAt={q.dataUpdatedAt} />
          </div>

          <div className="grid gap-4 lg:grid-cols-3">
            <div className="grid gap-4 sm:grid-cols-2 lg:col-span-2">
              {d.agent_list.length === 0 ? (
                <div className="card sm:col-span-2">
                  <Empty title="No agent has connected yet">Agents appear here once they register and open their tunnel.</Empty>
                </div>
              ) : (
                d.agent_list.map((a) => <AgentCard key={`${a.cluster}/${a.node}`} agent={a} />)
              )}
            </div>
            <div className="card overflow-hidden p-3">
              {d.location ? (
                <WorldMap sites={[d]} />
              ) : (
                <Empty title="No location">Give the site lat and lon labels to place it on the map.</Empty>
              )}
              <dl className="grid grid-cols-2 gap-3 p-3 text-sm">
                <div>
                  <dt className="text-xs text-slate-500">Clusters</dt>
                  <dd className="num text-white">{d.clusters}</dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Nodes</dt>
                  <dd className="num text-white">{d.nodes}</dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Agents online</dt>
                  <dd className="num text-white">
                    {d.agents.online}/{d.agents.total}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Last heard</dt>
                  <dd className="text-white">{ago(d.last_seen)}</dd>
                </div>
              </dl>
            </div>
          </div>
        </>
      )}
    </div>
  );
}

/** Links to the site's drift reports: one per cluster, and one for the
 * machines outside any cluster. */
function DriftLinks({ fleet, site, agents }: { fleet: string; site: string; agents: Agent[] }) {
  const clusters = [...new Set(agents.filter((a) => a.cluster).map((a) => a.cluster as string))].sort();
  const outside = agents.some((a) => !a.cluster);
  if (!clusters.length && !outside) return null;
  return (
    <div className="mt-3 flex flex-wrap items-center gap-2 text-xs">
      <span className="text-slate-500">Drift:</span>
      {clusters.map((c) => (
        <Link key={c} to={targetPath({ fleet, site, cluster: c })} className="text-sky-300 hover:text-white">
          {c}
        </Link>
      ))}
      {outside && (
        <Link to={targetPath({ fleet, site })} className="text-sky-300 hover:text-white">
          machines outside a cluster
        </Link>
      )}
    </div>
  );
}

function AgentCard({ agent: a }: { agent: Agent }) {
  const cluster = a.mode === "cluster";
  const title = cluster ? a.cluster : a.node;
  const to = `/agents/${agentPath({ fleet: a.fleet, site: a.site, cluster: a.cluster ?? "", node: a.node ?? "" })}`;
  return (
    <Link to={to} className="card group block p-5 transition hover:border-sky-400/30 hover:bg-ink-800/80 animate-fade-in">
      <div className="flex items-start justify-between gap-3">
        <div className="flex items-center gap-3">
          <div className={`rounded-xl p-2.5 ring-1 ${cluster ? "bg-violet-400/10 text-violet-300 ring-violet-400/20" : "bg-sky-400/10 text-sky-300 ring-sky-400/20"}`}>
            {cluster ? <Network className="h-5 w-5" /> : <Cpu className="h-5 w-5" />}
          </div>
          <div>
            <div className="font-medium text-white group-hover:text-sky-200">{title || "(unnamed)"}</div>
            <div className="text-xs text-slate-500">{cluster ? "Cluster agent" : `Node agent${a.cluster ? ` · ${a.cluster}` : ""}`}</div>
          </div>
        </div>
        <StatusBadge status={a.status} />
      </div>
      <div className="mt-5 grid grid-cols-3 gap-3 text-sm">
        <div>
          <div className="text-xs text-slate-500">Resources</div>
          <div className="num text-white">{fmt.format(a.resources)}</div>
        </div>
        <div>
          <div className="text-xs text-slate-500">Last heard</div>
          <div className="text-white">{ago(a.last_seen)}</div>
        </div>
        <div>
          <div className="text-xs text-slate-500">Full sync</div>
          <div className="text-white">{ago(a.last_full_sync)}</div>
        </div>
      </div>
      <div className="mt-4">
        <PathBadge agent={a} />
      </div>
      {a.syncing && (
        <div className="mt-4 inline-flex items-center gap-1.5 rounded-md bg-sky-400/10 px-2 py-1 text-xs text-sky-300">
          <RefreshCw className="h-3 w-3 animate-spin" /> {a.resync_reason ? `Resyncing: ${a.resync_reason}` : "Waiting for first snapshot"}
        </div>
      )}
    </Link>
  );
}
