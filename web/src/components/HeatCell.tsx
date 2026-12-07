import clsx from "clsx";
import { LAYERS } from "../lib/api";
import type { Severity } from "../lib/drift";

// One heatmap cell (ADR-0027). Never colour alone: the number is in the
// cell, unknown-only cells are hatched, and the aria-label and tooltip say
// it in words.

/** Five buckets, clean to worst. */
export const BUCKETS = [
  "bg-emerald-500/10 text-emerald-200/80",
  "bg-amber-300/20 text-amber-100",
  "bg-amber-400/35 text-amber-50",
  "bg-rose-400/40 text-rose-50",
  "bg-rose-500/65 text-white",
];

/** The bucket of a share (0-1) of a row's targets with drift. */
export function shareBucket(share: number): number {
  if (share <= 0) return 0;
  if (share < 0.05) return 1;
  if (share < 0.2) return 2;
  if (share < 0.5) return 3;
  return 4;
}

/** The bucket of a target's drift items: 0, 1, 2-5, 6-20, more. */
export function countBucket(n: number): number {
  if (n <= 0) return 0;
  if (n === 1) return 1;
  if (n <= 5) return 2;
  if (n <= 20) return 3;
  return 4;
}

export const SEVERITY_DOT: Record<Severity, string> = {
  critical: "bg-rose-500",
  high: "bg-orange-400",
  medium: "bg-amber-300",
  low: "bg-sky-300",
};

const hatch = { backgroundImage: "repeating-linear-gradient(135deg, rgb(148 163 184 / 0.25) 0 2px, transparent 2px 6px)" };

export interface HeatCellProps {
  layer: number;
  /** The number shown: targets with drift, or a target's drift items. */
  value: number;
  bucket: number;
  /** No drift, but something couldn't be seen. */
  unknownOnly: boolean;
  /** Words for the tooltip and screen readers, after the layer name. */
  detail: string;
  invariantsFailed?: number;
  worstSeverity?: Severity;
  onClick?: () => void;
}

export function HeatCell({ layer, value, bucket, unknownOnly, detail, invariantsFailed = 0, worstSeverity, onClick }: HeatCellProps) {
  const label = `${LAYERS[layer] ?? `Layer ${layer}`}: ${detail}${invariantsFailed ? `, ${invariantsFailed} invariant${invariantsFailed === 1 ? "" : "s"} failed${worstSeverity ? ` (${worstSeverity})` : ""}` : ""}`;
  const shown = unknownOnly && value === 0 ? "?" : value > 0 ? String(value) : "";
  const cls = clsx(
    "relative flex h-9 min-w-12 items-center justify-center rounded-md text-xs font-medium num ring-1 ring-inset ring-white/5",
    unknownOnly && value === 0 ? "bg-slate-500/10 text-slate-300" : BUCKETS[Math.min(Math.max(bucket, 0), 4)],
    onClick && "cursor-pointer transition hover:ring-sky-300/60",
  );
  const body = (
    <>
      {shown}
      {invariantsFailed > 0 && (
        <span
          data-testid="invariant-marker"
          className={clsx("absolute right-1 top-1 h-1.5 w-1.5 rounded-full", worstSeverity ? SEVERITY_DOT[worstSeverity] : "bg-slate-300")}
        />
      )}
    </>
  );
  const style = unknownOnly && value === 0 ? hatch : undefined;
  return onClick ? (
    <button type="button" className={cls} style={style} title={label} aria-label={label} onClick={onClick}>
      {body}
    </button>
  ) : (
    <div role="img" className={cls} style={style} title={label} aria-label={label}>
      {body}
    </div>
  );
}
