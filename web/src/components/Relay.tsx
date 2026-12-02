import clsx from "clsx";
import { Radio, ShieldAlert, ShieldCheck } from "lucide-react";
import type { Agent, SiteAgentRef, SiteRelay } from "../lib/api";
import { ago } from "../lib/time";

// Site relays (ADR-0019): which agent relays a site, in which trust mode,
// and how each agent reaches the hub.

export function refName(r?: SiteAgentRef): string {
  if (!r) return "";
  return r.node || r.cluster || "(unnamed)";
}

const pathTone = {
  direct: { label: "Direct", chip: "bg-slate-500/10 text-slate-300 ring-slate-500/20", title: "Connects to the hub itself" },
  relayed: {
    label: "Relayed",
    chip: "bg-sky-400/10 text-sky-300 ring-sky-400/20",
    title: "Its own encrypted connection runs end to end through the site relay: the relay can't read or change it",
  },
  vouched: {
    label: "Vouched",
    chip: "bg-amber-400/10 text-amber-300 ring-amber-400/20",
    title: "A trusted relay checked this machine's certificate and speaks for it: not authenticated end to end",
  },
} as const;

/** How one agent reaches the hub. */
export function PathBadge({ agent: a }: { agent: Agent }) {
  if (!a.path) return null;
  const t = pathTone[a.path];
  const via = a.path === "direct" ? "" : refName(a.via);
  return (
    <span title={t.title} className={clsx("inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-xs ring-1 ring-inset", t.chip)}>
      {a.path === "vouched" ? <ShieldAlert className="h-3 w-3" /> : a.path === "relayed" ? <ShieldCheck className="h-3 w-3" /> : null}
      {t.label}
      {via && <span className="text-slate-400">via {via}</span>}
    </span>
  );
}

/** The site's relay and its trust mode. */
export function RelayPanel({ relay }: { relay?: SiteRelay }) {
  if (!relay) return null;
  const trusted = relay.trust === "trusted";
  return (
    <div className="flex flex-wrap items-center gap-2 text-sm" data-testid="site-relay">
      <Radio className="h-4 w-4 text-slate-400" />
      {relay.agent ? (
        <span className="text-white">
          Relay: {refName(relay.agent)} <span className="text-slate-500">({relay.mode === "node" ? "node agent" : "cluster agent"})</span>
        </span>
      ) : (
        <span className="text-slate-400">No relay: agents connect directly</span>
      )}
      <span
        className={clsx(
          "rounded-md px-2 py-0.5 text-xs ring-1 ring-inset",
          trusted ? "bg-amber-400/10 text-amber-300 ring-amber-400/20" : "bg-emerald-400/10 text-emerald-300 ring-emerald-400/20",
        )}
        title={
          trusted
            ? "Trusted mode: the relay vouches for the site's agents"
            : "Blind mode: every agent is authenticated end to end; the relay only forwards"
        }
      >
        {trusted ? "Trusted relay" : "Blind relay"}
      </span>
      {relay.lost && <span className="text-xs text-amber-300">relay lost, waiting for it ({ago(relay.since)})</span>}
    </div>
  );
}
