import { ArrowLeft, Search, X } from "lucide-react";
import { useDeferredValue, useMemo, useState } from "react";
import { Link, useParams } from "react-router";
import { EventList, PodLogs } from "../components/AgentTools";
import { FirmwareStatusLine } from "../components/FirmwareStatus";
import { JsonView } from "../components/JsonView";
import { PolicyPanel } from "../components/PolicyPanel";
import { ToolsPanel } from "../components/ToolsPanel";
import { Chip, Empty, ErrorBox, Skeleton } from "../components/Ui";
import { type AgentRef, LAYERS, type Resource, useResource, useResources } from "../lib/api";
import { ago, fmt } from "../lib/time";

export function AgentPage() {
  const p = useParams();
  const agent: AgentRef = { fleet: p.fleet ?? "", site: p.site ?? "", cluster: p.cluster === "-" ? "" : (p.cluster ?? ""), node: p.node === "-" ? "" : (p.node ?? "") };
  const [layer, setLayer] = useState(0);
  const [kind, setKind] = useState("");
  const [q, setQ] = useState("");
  const search = useDeferredValue(q);
  const [open, setOpen] = useState<Resource | null>(null);
  const [view, setView] = useState<"inventory" | "tools" | "policy">("inventory");
  const res = useResources(agent, { layer, kind, q: search });
  const facets = res.data?.pages[0]?.facets ?? [];
  const rows = res.data?.pages.flatMap((pg) => pg.resources) ?? [];

  const layers = useMemo(() => {
    const m = new Map<number, number>();
    for (const f of facets) m.set(f.layer, (m.get(f.layer) ?? 0) + f.count);
    return [...m.entries()].sort((a, b) => a[0] - b[0]);
  }, [facets]);
  const total = layers.reduce((n, [, c]) => n + c, 0);
  const kinds = facets.filter((f) => !layer || f.layer === layer);
  const title = agent.node || agent.cluster;

  return (
    <div className="space-y-6">
      <Link to={`/sites/${encodeURIComponent(agent.fleet)}/${encodeURIComponent(agent.site)}`} className="inline-flex items-center gap-1.5 text-sm text-slate-400 hover:text-white">
        <ArrowLeft className="h-4 w-4" /> {agent.site}
      </Link>
      <div>
        <div className="text-xs uppercase tracking-wider text-slate-500">
          {agent.fleet} / {agent.site} {agent.cluster && `/ ${agent.cluster}`}
        </div>
        <h1 className="mt-1 text-2xl font-semibold tracking-tight text-white">{title}</h1>
        <p className="text-sm text-slate-400">{agent.node ? "Node agent: the host, its OS and Kubernetes install" : "Cluster agent: what runs in the cluster"}</p>
      </div>

      <div className="flex gap-1 rounded-xl bg-white/[0.03] p-1 ring-1 ring-white/5 sm:w-fit" role="tablist">
        {(["inventory", "tools", "policy"] as const).map((v) => (
          <button key={v} type="button" role="tab" aria-selected={view === v} onClick={() => setView(v)} className={`rounded-lg px-4 py-1.5 text-sm capitalize transition ${view === v ? "bg-white/10 text-white" : "text-slate-400 hover:text-slate-200"}`}>
            {v}
          </button>
        ))}
      </div>

      {view === "tools" && <ToolsPanel agent={agent} />}
      {view === "policy" && <PolicyPanel agent={agent} />}
      {view === "inventory" && inventory()}
      {open && <Drawer agent={agent} resource={open} onClose={() => setOpen(null)} />}
    </div>
  );

  // A render function, not a component: a nested component would remount
  // (and the search box lose focus) on every render.
  function inventory() {
    return (
      <>
      {!agent.node && (
        <section className="card p-5">
          <h2 className="mb-2 text-sm font-medium text-slate-300">Recent warnings</h2>
          <EventList agent={agent} filter={{ type: "Warning" }} limit={5} />
        </section>
      )}

      {agent.node && (layer === 0 || layer === 1) && <FirmwareStatusLine agent={agent} />}

      <div className="flex flex-wrap gap-2 border-b border-white/5 pb-3">
        <Tab active={layer === 0} onClick={() => { setLayer(0); setKind(""); }} label="All layers" count={total} />
        {layers.map(([l, c]) => (
          <Tab key={l} active={layer === l} onClick={() => { setLayer(l); setKind(""); }} label={LAYERS[l] ?? `Layer ${l}`} count={c} />
        ))}
      </div>

      <div className="flex flex-wrap items-center gap-3">
        <div className="relative min-w-56 flex-1 sm:max-w-xs">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-500" />
          <input
            value={q}
            onChange={(e) => setQ(e.target.value)}
            placeholder="Search names…"
            className="w-full rounded-lg bg-ink-950/60 py-2 pl-9 pr-3 text-sm text-white ring-1 ring-white/10 placeholder:text-slate-600 focus:outline-none focus:ring-2 focus:ring-sky-400/50"
          />
        </div>
        <div className="flex flex-wrap gap-2">
          {kinds.map((f) => (
            <Chip key={`${f.layer}/${f.kind}`} active={kind === f.kind} onClick={() => setKind(kind === f.kind ? "" : f.kind)}>
              {f.kind} <span className="text-slate-500">{f.count}</span>
            </Chip>
          ))}
        </div>
      </div>

      <div className="card overflow-hidden">
        {res.error ? (
          <div className="p-4">
            <ErrorBox error={res.error} />
          </div>
        ) : res.isPending ? (
          <div className="space-y-2 p-5">{Array.from({ length: 8 }, (_, i) => <Skeleton key={i} className="h-9" />)}</div>
        ) : rows.length === 0 ? (
          <Empty title="Nothing reported here yet">The agent sends a full snapshot when it connects, then changes as they happen.</Empty>
        ) : (
          <table className="w-full text-sm">
            <thead className="text-left text-xs uppercase tracking-wider text-slate-500">
              <tr>
                <th className="px-5 py-3 font-medium">Name</th>
                <th className="px-3 py-3 font-medium">Kind</th>
                <th className="px-3 py-3 font-medium">Layer</th>
                <th className="px-5 py-3 font-medium">Changed</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {rows.map((r) => (
                <tr key={`${r.layer}/${r.api_version}/${r.kind}/${r.namespace}/${r.name}`} onClick={() => setOpen(r)} className="cursor-pointer transition hover:bg-white/[0.03]">
                  <td className="px-5 py-2.5">
                    <div className="font-medium text-white">{r.name}</div>
                    {r.namespace && <div className="text-xs text-slate-500">{r.namespace}</div>}
                  </td>
                  <td className="px-3 py-2.5 text-slate-300">{r.kind}</td>
                  <td className="px-3 py-2.5 text-slate-400">{LAYERS[r.layer] ?? r.layer}</td>
                  <td className="px-5 py-2.5 text-slate-400">{ago(r.updated_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {res.hasNextPage && (
          <div className="border-t border-white/5 px-5 py-3 text-right">
            <button type="button" onClick={() => res.fetchNextPage()} className="rounded-lg px-3 py-1.5 text-xs text-slate-300 ring-1 ring-white/10 hover:bg-white/5">
              {res.isFetchingNextPage ? "Loading…" : `Load more (${fmt.format(rows.length)} shown)`}
            </button>
          </div>
        )}
      </div>
      </>
    );
  }
}

function Tab({ active, onClick, label, count }: { active: boolean; onClick: () => void; label: string; count: number }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`rounded-lg px-3 py-1.5 text-sm transition ${active ? "bg-white/10 text-white" : "text-slate-400 hover:bg-white/5 hover:text-slate-200"}`}
    >
      {label} <span className="num ml-1 text-xs text-slate-500">{fmt.format(count)}</span>
    </button>
  );
}

/** The container names in a reported Pod body (spec.containers[].name). */
export function podContainers(body: unknown): string[] {
  const spec = (body as { spec?: { containers?: { name?: string }[] } } | undefined)?.spec;
  return (spec?.containers ?? []).map((c) => c.name ?? "").filter(Boolean);
}

/** Kubernetes objects a cluster agent watches (not its own summaries). */
function isKubeObject(r: Resource): boolean {
  return r.layer >= 3 && !r.api_version.endsWith(".blueprint.dev/v1alpha1");
}

function Drawer({ agent, resource, onClose }: { agent: AgentRef; resource: Resource; onClose: () => void }) {
  const q = useResource(agent, resource);
  // Logs and events are asked of the cluster agent, live.
  const live = !agent.node && isKubeObject(resource);
  return (
    <div className="fixed inset-0 z-30 flex justify-end bg-black/40 backdrop-blur-sm" onClick={onClose}>
      <aside className="h-full w-full max-w-2xl overflow-y-auto border-l border-white/10 bg-ink-900 p-6 shadow-2xl animate-fade-in" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-start justify-between gap-4">
          <div>
            <div className="text-xs uppercase tracking-wider text-slate-500">
              {resource.kind} · {LAYERS[resource.layer] ?? resource.layer}
            </div>
            <h2 className="mt-1 break-all text-lg font-semibold text-white">{resource.name}</h2>
            <div className="mt-1 text-xs text-slate-500">
              {[resource.api_version, resource.namespace, `changed ${ago(resource.updated_at)}`, `version ${resource.version}`].filter(Boolean).join(" · ")}
            </div>
          </div>
          <button type="button" onClick={onClose} className="rounded-lg p-2 text-slate-400 ring-1 ring-white/10 hover:bg-white/5 hover:text-white">
            <X className="h-4 w-4" />
          </button>
        </div>
        {live && resource.kind === "Pod" && resource.namespace && (
          <section className="mt-5">
            <h3 className="mb-2 text-sm font-medium text-slate-300">Logs</h3>
            <PodLogs agent={agent} namespace={resource.namespace} pod={resource.name} containers={podContainers(q.data?.body)} />
          </section>
        )}
        {live && (
          <section className="mt-5">
            <h3 className="mb-1 text-sm font-medium text-slate-300">Events</h3>
            <EventList agent={agent} filter={{ namespace: resource.namespace, kind: resource.kind, name: resource.name }} compact />
          </section>
        )}
        <div className="mt-5">
          {q.error ? <ErrorBox error={q.error} /> : q.data ? <JsonView value={q.data.body} /> : <Skeleton className="h-64" />}
        </div>
        <p className="mt-4 text-xs text-slate-500">Secrets never leave the site: credential-like values appear as [redacted] or a fingerprint.</p>
      </aside>
    </div>
  );
}
