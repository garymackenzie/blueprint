// The hub's read API (#27), as the UI uses it. Every request carries the
// session cookie and the X-Blueprint-UI header the hub requires with it.
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";

export type AgentStatus = "online" | "stale" | "offline";
export type SiteStatus = "online" | "degraded" | "offline" | "unknown";

export interface Whoami {
  name: string;
  role: string;
  fleets: string[];
}

export interface AgentCounts {
  total: number;
  online: number;
  stale: number;
  offline: number;
}

export interface Summary {
  fleets: number;
  sites: number;
  clusters: number;
  nodes: number;
  agents: AgentCounts;
  sites_by_status: Record<SiteStatus, number>;
  resources: number;
}

export interface Site {
  fleet: string;
  site: string;
  labels: Record<string, string>;
  location?: { lat: number; lon: number };
  clusters: number;
  nodes: number;
  agents: AgentCounts;
  last_seen?: string;
  status: SiteStatus;
}

export interface Agent {
  fleet: string;
  site: string;
  cluster?: string;
  node?: string;
  mode: "cluster" | "node";
  status: AgentStatus;
  last_seen?: string;
  last_full_sync?: string;
  generation: number;
  syncing: boolean;
  resync_reason?: string;
  resources: number;
  // How the agent last reached the hub (ADR-0019), and through which relay.
  path?: AgentPathKind;
  via?: SiteAgentRef;
}

export type AgentPathKind = "direct" | "relayed" | "vouched";

export interface SiteAgentRef {
  cluster?: string;
  node?: string;
}

export interface SiteRelay {
  agent?: SiteAgentRef;
  mode?: "cluster" | "node";
  trust: "blind" | "trusted";
  epoch: number;
  since: string;
  lost?: boolean;
}

export interface SiteDetail extends Site {
  agent_list: Agent[];
  relay?: SiteRelay;
}

export interface Resource {
  layer: number;
  api_version: string;
  kind: string;
  namespace?: string;
  name: string;
  version: string;
  updated_at: string;
}

export interface Facet {
  layer: number;
  kind: string;
  count: number;
}

export class HubError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

export async function api<T>(path: string, init: RequestInit = {}): Promise<T> {
  const res = await fetch(path, {
    ...init,
    credentials: "same-origin",
    headers: { "X-Blueprint-UI": "1", "Content-Type": "application/json", ...init.headers },
  });
  if (!res.ok) {
    let msg = res.statusText;
    try {
      const body = (await res.json()) as { error?: string };
      if (body.error) msg = body.error;
    } catch {
      /* not JSON */
    }
    throw new HubError(res.status, msg);
  }
  if (res.status === 204) return undefined as T;
  return (await res.json()) as T;
}

export const signIn = (token: string) => api<Whoami>("/api/v1/session", { method: "POST", body: JSON.stringify({ token }) });
export const signOut = () => api<void>("/api/v1/session", { method: "DELETE" });

/** How often live views refresh. */
export const LIVE_MS = 5000;

export function useWhoami() {
  return useQuery({ queryKey: ["whoami"], queryFn: () => api<Whoami>("/api/v1/whoami"), retry: false, staleTime: 60_000 });
}

export function useSummary() {
  return useQuery({ queryKey: ["summary"], queryFn: () => api<Summary>("/api/v1/fleet/summary"), refetchInterval: LIVE_MS });
}

export interface SiteFilter {
  q: string;
  status: SiteStatus | "";
  fleet: string;
}

function qs(params: Record<string, string | number | undefined>): string {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== undefined && v !== "") p.set(k, String(v));
  const s = p.toString();
  return s ? `?${s}` : "";
}

export function useSites(filter: SiteFilter, pageSize = 100) {
  return useInfiniteQuery({
    queryKey: ["sites", filter, pageSize],
    queryFn: ({ pageParam }) =>
      api<{ sites: Site[]; next: string }>(`/api/v1/sites${qs({ ...filter, limit: pageSize, cursor: pageParam })}`),
    initialPageParam: "",
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval: LIVE_MS,
  });
}

/** Every site with a location, for the map (a few pages of 500 at most). */
export function useMapSites() {
  return useQuery({
    queryKey: ["map-sites"],
    queryFn: async () => {
      const out: Site[] = [];
      let cursor = "";
      for (let i = 0; i < 40; i++) {
        const page = await api<{ sites: Site[]; next: string }>(`/api/v1/sites${qs({ limit: 500, cursor })}`);
        out.push(...page.sites.filter((s) => s.location));
        if (!page.next) break;
        cursor = page.next;
      }
      return out;
    },
    refetchInterval: LIVE_MS * 2,
  });
}

export function useSite(fleet: string, site: string) {
  return useQuery({
    queryKey: ["site", fleet, site],
    queryFn: () => api<SiteDetail>(`/api/v1/sites/${encodeURIComponent(fleet)}/${encodeURIComponent(site)}`),
    refetchInterval: LIVE_MS,
  });
}

export interface AgentRef {
  fleet: string;
  site: string;
  cluster: string; // "-" for none
  node: string; // "-" for none
}

export function agentPath(a: AgentRef): string {
  return [a.fleet, a.site, a.cluster || "-", a.node || "-"].map(encodeURIComponent).join("/");
}

export function useResources(agent: AgentRef, filter: { layer: number; kind: string; q: string }) {
  return useInfiniteQuery({
    queryKey: ["resources", agent, filter],
    queryFn: ({ pageParam }) =>
      api<{ resources: Resource[]; next: string; facets: Facet[] }>(
        `/api/v1/agents/${agentPath(agent)}/resources${qs({ layer: filter.layer || undefined, kind: filter.kind, q: filter.q, limit: 200, cursor: pageParam })}`,
      ),
    initialPageParam: "",
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval: LIVE_MS * 3,
  });
}

export function useResource(agent: AgentRef, r: Resource | null) {
  return useQuery({
    enabled: r !== null,
    queryKey: ["resource", agent, r?.layer, r?.api_version, r?.kind, r?.namespace, r?.name],
    queryFn: () =>
      api<{ resource: Resource; body: unknown }>(
        `/api/v1/agents/${agentPath(agent)}/resource${qs({ layer: r!.layer, api_version: r!.api_version, kind: r!.kind, namespace: r!.namespace, name: r!.name })}`,
      ),
  });
}

export const LAYERS: Record<number, string> = {
  1: "Firmware",
  2: "OS",
  3: "Kubernetes",
  4: "CNI / CSI",
  5: "Operators",
  6: "Workloads",
};

// Agent tools over MCP (ADR-0016): listing needs viewer, calling operator.

const ROLES = ["viewer", "operator", "approver", "admin"];

/** Whether role is at least min (viewer < operator < approver < admin). */
export function roleAtLeast(role: string | undefined, min: string): boolean {
  return ROLES.indexOf(role ?? "") >= ROLES.indexOf(min);
}

export interface ToolInfo {
  name: string;
  title?: string;
  description?: string;
  read_only: boolean;
  input_schema?: { properties?: Record<string, { type?: string; description?: string }>; required?: string[] };
}

/** A tool's answer. result is cluster data: untrusted, shown as text only. */
export interface ToolResult<T = unknown> {
  is_error: boolean;
  result?: T;
  text?: string;
  untrusted: boolean;
  duration_ms: number;
}

export function useAgentTools(agent: AgentRef, enabled = true) {
  return useQuery({
    enabled,
    queryKey: ["tools", agent],
    queryFn: () => api<{ tools: ToolInfo[] }>(`/api/v1/agents/${agentPath(agent)}/tools`),
    retry: false,
    staleTime: 30_000,
  });
}

export function callTool<T = unknown>(agent: AgentRef, tool: string, args: Record<string, unknown>, timeoutSeconds = 30) {
  return api<ToolResult<T>>(`/api/v1/agents/${agentPath(agent)}/tools/${encodeURIComponent(tool)}/call`, {
    method: "POST",
    body: JSON.stringify({ arguments: args, timeout_seconds: timeoutSeconds }),
  });
}

/** Calls a tool as a query: refreshed every refreshMs if set, while enabled. */
export function useToolQuery<T>(agent: AgentRef, tool: string, args: Record<string, unknown>, opts: { enabled?: boolean; refreshMs?: number } = {}) {
  return useQuery({
    enabled: opts.enabled ?? true,
    queryKey: ["tool", agent, tool, args],
    queryFn: () => callTool<T>(agent, tool, args),
    refetchInterval: opts.refreshMs,
    retry: false,
  });
}

export interface LogsResult {
  pod: string;
  container?: string;
  lines: string[];
  redacted: number;
  truncated?: boolean;
}

export interface KubeEvent {
  type: string;
  reason: string;
  message: string;
  object: string;
  count: number;
  first?: string;
  last?: string;
  source?: string;
}

export interface EventsResult {
  events: KubeEvent[];
  matched: number;
  incomplete?: boolean;
}

// Tool policies (ADR-0016): read by anyone, changed by admins.

export interface PolicyScope {
  fleet: string;
  site?: string;
  cluster?: string;
  node?: string;
  level: "fleet" | "site" | "agent";
}

export interface ToolPolicy {
  scope: PolicyScope;
  disabled_tools: string[];
  allow_read_write: boolean;
  updated_by?: string;
  updated_at?: string;
}

export interface EffectivePolicy {
  policy: ToolPolicy | null;
  source: "fleet" | "site" | "agent" | "default";
  version: number;
  write_locked: boolean;
  capabilities: string[];
}

export function useToolPolicy(agent: AgentRef) {
  return useQuery({
    queryKey: ["tool-policy", agent],
    queryFn: () => api<EffectivePolicy>(`/api/v1/agents/${agentPath(agent)}/tool-policy`),
    refetchInterval: LIVE_MS * 3,
  });
}

/** The policies stored for a fleet (its own, its sites', its agents'). */
export function useFleetPolicies(fleet: string) {
  return useQuery({
    queryKey: ["tool-policies", fleet],
    queryFn: () => api<{ policies: ToolPolicy[] }>(`/api/v1/tool-policies?fleet=${encodeURIComponent(fleet)}`),
  });
}

/** The API path of a policy for agent at level. */
export function policyPath(agent: AgentRef, level: PolicyScope["level"]): string {
  const parts =
    level === "fleet" ? [agent.fleet, "-", "-", "-"] : level === "site" ? [agent.fleet, agent.site, "-", "-"] : [agent.fleet, agent.site, agent.cluster || "-", agent.node || "-"];
  return `/api/v1/tool-policies/${parts.map(encodeURIComponent).join("/")}`;
}

export const setToolPolicy = (agent: AgentRef, level: PolicyScope["level"], p: { disabled_tools: string[]; allow_read_write: boolean }) =>
  api<{ policy: ToolPolicy; version: number }>(policyPath(agent, level), { method: "PUT", body: JSON.stringify(p) });

export const clearToolPolicy = (agent: AgentRef, level: PolicyScope["level"]) => api<{ version: number }>(policyPath(agent, level), { method: "DELETE" });
