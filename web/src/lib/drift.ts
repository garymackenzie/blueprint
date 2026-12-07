// Drift (ADR-0026, ADR-0027): types matching internal/hub/drift and the
// hooks over /api/v1/drift. Everything in a report that came from an agent
// is cluster data: the UI renders it as text only.
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { api, LIVE_MS } from "./api";

export type DriftState = "in-sync" | "drifted" | "missing" | "unexpected" | "unknown";
export type Severity = "critical" | "high" | "medium" | "low";
export type ReportStatus = "ok" | "desired-invalid";

export interface TargetID {
  fleet: string;
  site: string;
  cluster?: string;
}

export interface LayerSummary {
  layer: number;
  inSync: number;
  drifted: number;
  missing: number;
  unexpected: number;
  unknown: number;
  unchecked: number;
  invariantsFailed: number;
  worstSeverity?: Severity;
}

/** One target's report, as lists show it. */
export interface DriftSummary {
  target: TargetID;
  status: ReportStatus;
  digest: string;
  layers: LayerSummary[];
  drifted: number;
  unknown: number;
  failedInvariants: number;
  stale: boolean;
  computedAt: string;
  changedAt: string;
}

export interface HeatCellData {
  layer: number;
  drifted: number;
  unknownOnly: number;
  clean: number;
  items: number;
  invariantsFailed: number;
  worstSeverity?: Severity;
}

export interface HeatRow {
  key: string;
  none?: boolean;
  other?: boolean;
  targets: number;
  cells: HeatCellData[];
}

export interface Heatmap {
  by: "group" | "label" | "none";
  label?: string;
  targets: number;
  invalid: number;
  rows: HeatRow[];
  truncatedRows: number;
  computedAt: string;
}

export interface Facets {
  groups: { name: string; targets: number; drifted: number }[];
  labels: { key: string; values: { value: string; targets: number }[] }[];
  truncated: boolean;
  /** Arrives with #34; its presence turns the fingerprint filter on. */
  fingerprints?: { fingerprint: string; targets: number }[];
}

export interface FleetTotals {
  fleet: string;
  targets: number;
  drifted: number;
  unknownOnly: number;
  failedInvariants: number;
  stale: number;
  invalid: number;
}

/** The ?layer= names, by layer number (the desired-state sections). */
export const LAYER_PARAMS: Record<number, string> = {
  1: "firmware",
  2: "os",
  3: "kubernetes",
  4: "cni-csi",
  5: "operators",
  6: "workloads",
};

export const STATES: DriftState[] = ["drifted", "missing", "unexpected", "unknown", "in-sync"];

/** The shared filter (ADR-0027), as kept in the page's URL. */
export interface DriftFilter {
  groups: string[];
  labels: string[]; // KEY=VALUE
  layer: string;
  state: string;
  stale: boolean;
  invalid: boolean;
  fingerprint: string;
}

export function readFilter(sp: URLSearchParams): DriftFilter {
  return {
    groups: sp.getAll("group"),
    labels: sp.getAll("label"),
    layer: sp.get("layer") ?? "",
    state: sp.get("state") ?? "",
    stale: sp.get("stale") === "true",
    invalid: sp.get("status") === "desired-invalid",
    fingerprint: sp.get("fingerprint") ?? "",
  };
}

/** The API query for f, plus any extra parameters. */
export function filterQuery(f: DriftFilter, extra: Record<string, string> = {}): string {
  const p = new URLSearchParams();
  for (const g of f.groups) p.append("group", g);
  for (const l of f.labels) p.append("label", l);
  if (f.layer) p.set("layer", f.layer);
  if (f.state) p.set("state", f.state);
  if (f.stale) p.set("stale", "true");
  if (f.invalid) p.set("status", "desired-invalid");
  if (f.fingerprint) p.set("fingerprint", f.fingerprint);
  for (const [k, v] of Object.entries(extra)) if (v) p.set(k, v);
  const s = p.toString();
  return s ? `?${s}` : "";
}

const fleetPath = (fleet: string) => `/api/v1/drift/${encodeURIComponent(fleet)}`;

export function useDriftFleets() {
  return useQuery({
    queryKey: ["drift-fleets"],
    queryFn: () => api<{ fleets: FleetTotals[] }>("/api/v1/drift"),
    refetchInterval: LIVE_MS * 6,
  });
}

export function useHeatmap(fleet: string, f: DriftFilter, by: string) {
  return useQuery({
    queryKey: ["drift-heatmap", fleet, f, by],
    queryFn: () => api<Heatmap>(`${fleetPath(fleet)}/heatmap${filterQuery(f, { by })}`),
    refetchInterval: LIVE_MS * 3,
  });
}

/** Facets for the filter bar: narrowed by layer, state and flags only, so
 * picking a group doesn't hide the others. */
export function useFacets(fleet: string, f: DriftFilter) {
  const base: DriftFilter = { ...f, groups: [], labels: [], fingerprint: "" };
  return useQuery({
    queryKey: ["drift-facets", fleet, base],
    queryFn: () => api<Facets>(`${fleetPath(fleet)}/facets${filterQuery(base)}`),
    refetchInterval: LIVE_MS * 12,
  });
}

/** Rows per page of the target list, and how many the page loads at most. */
export const LIST_PAGE = 200;
export const LIST_MOST = 5000;

/** The fleet's targets, most drift first, a page at a time. */
export function useDriftList(fleet: string, f: DriftFilter) {
  return useInfiniteQuery({
    queryKey: ["drift-list", fleet, f],
    queryFn: ({ pageParam }) =>
      api<{ targets: DriftSummary[]; next?: string }>(`${fleetPath(fleet)}${filterQuery(f, { limit: String(LIST_PAGE), after: pageParam })}`),
    initialPageParam: "",
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval: LIVE_MS * 3,
  });
}

/** The page of one target's report. */
export function targetPath(t: TargetID): string {
  const base = `/drift/${encodeURIComponent(t.fleet)}/${encodeURIComponent(t.site)}`;
  return t.cluster ? `${base}?cluster=${encodeURIComponent(t.cluster)}` : base;
}
