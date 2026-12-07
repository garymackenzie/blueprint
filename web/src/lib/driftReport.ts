// One target's drift report (ADR-0026): the types matching
// internal/hub/drift.Report and the hooks over its routes. Actual values,
// resource names and invariant evidence are cluster data: text only.
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { api, LIVE_MS } from "./api";
import type { DriftState, LayerSummary, ReportStatus, Severity, TargetID } from "./drift";

export interface ScopeRef {
  scope: string; // "Global", "Group asia", "Site site-0042", ...
  file?: string;
  line?: number;
}

export interface DriftEntry {
  layer: number;
  state: DriftState;
  resource: { agent: string; group?: string; kind?: string; namespace?: string; name?: string };
  path?: string;
  op?: string;
  order?: string;
  expected?: unknown;
  actual?: unknown;
  truncated?: boolean;
  reason?: string;
  from?: string;
  setBy: ScopeRef;
  /** Arrives with #35: who manages the resource. The column shows once an entry has it. */
  ownership?: string;
}

export interface InvariantResult {
  rule: string;
  layer: number;
  severity: Severity;
  status: "pass" | "fail" | "unknown";
  reason?: string;
  checked: number;
  excepted?: number;
  stale?: boolean;
}

export interface DriftReport {
  target: TargetID;
  engine: number;
  revision: number;
  render: string;
  agents: { id: string; mode: string; synced: boolean; stale?: boolean }[];
  stale?: boolean;
  layers: LayerSummary[];
  entries: DriftEntry[];
  truncated?: number;
  invariants: InvariantResult[];
}

export interface StoredReport {
  report: DriftReport | null;
  status: ReportStatus;
  digest: string;
  computedAt: string;
  changedAt: string;
}

export interface HistoryEntry {
  recordedAt: string;
  status: ReportStatus;
  revision: number;
  digest: string;
  layers: LayerSummary[];
}

export interface TraceStep extends ScopeRef {
  action: "set" | "override" | "merge" | "remove" | "lock";
  value?: unknown;
}

/** /api/v1/{base}/{fleet}/sites/{site}[/rest][?cluster=]. */
export function targetAPI(base: "drift" | "desired", t: TargetID, rest = "", query: Record<string, string> = {}): string {
  const p = new URLSearchParams();
  if (t.cluster) p.set("cluster", t.cluster);
  for (const [k, v] of Object.entries(query)) if (v) p.set(k, v);
  const s = p.toString();
  return `/api/v1/${base}/${encodeURIComponent(t.fleet)}/sites/${encodeURIComponent(t.site)}${rest}${s ? `?${s}` : ""}`;
}

export function useDriftReport(t: TargetID) {
  return useQuery({
    queryKey: ["drift-report", t],
    queryFn: () => api<StoredReport>(targetAPI("drift", t)),
    refetchInterval: LIVE_MS * 3,
  });
}

export function useDriftHistory(t: TargetID) {
  return useInfiniteQuery({
    queryKey: ["drift-history", t],
    queryFn: ({ pageParam }) => api<{ entries: HistoryEntry[] }>(targetAPI("drift", t, "/history", { limit: "20", before: pageParam })),
    initialPageParam: "",
    getNextPageParam: (last) => (last.entries.length === 20 ? last.entries[19]?.recordedAt : undefined),
  });
}

/** The fleet's head desired-state revision, to tell when a report is behind. */
export function useDesiredHead(fleet: string) {
  return useQuery({
    queryKey: ["desired-head", fleet],
    queryFn: () => api<{ revision: { id: number } | null }>(`/api/v1/desired/${encodeURIComponent(fleet)}`),
    refetchInterval: LIVE_MS * 6,
  });
}

/** The chain of scopes that set a desired-state path, fetched on demand. */
export function useExplain(t: TargetID, path: string, enabled: boolean) {
  return useQuery({
    queryKey: ["explain", t, path],
    queryFn: () => api<{ steps: TraceStep[] }>(targetAPI("desired", t, "/explain", { path })),
    enabled: enabled && !!path,
    staleTime: LIVE_MS * 12,
  });
}
