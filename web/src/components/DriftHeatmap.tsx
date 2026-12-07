import { LAYERS } from "../lib/api";
import { type HeatCellData, type Heatmap, type HeatRow, LAYER_PARAMS } from "../lib/drift";
import { HeatCell, shareBucket } from "./HeatCell";

// The fleet heatmap (ADR-0027): a row per desired-state group or label
// value, a column per layer, each cell the targets with drift there.

const LAYER_NUMS = Object.keys(LAYERS).map(Number);

/** What a click on a cell narrows the filter to. */
export interface CellPick {
  /** The row's group or label value; empty for "(none)" or "(other)". */
  key: string;
  none: boolean;
  layer: string;
}

function cellDetail(c: HeatCellData | undefined, targets: number): string {
  if (!c) return `no drift in ${targets} target${targets === 1 ? "" : "s"}`;
  const parts = [`${c.drifted} of ${targets} drifted`];
  if (c.unknownOnly) parts.push(`${c.unknownOnly} unknown`);
  return parts.join(", ");
}

function rowLabel(hm: Heatmap, row: HeatRow): string {
  if (row.other) return "(other)";
  if (row.none) return hm.by === "group" ? "(no group)" : `(no ${hm.label ?? "label"})`;
  return row.key;
}

export function DriftHeatmap({ heatmap, onPick }: { heatmap: Heatmap; onPick?: (p: CellPick) => void }) {
  const rows = heatmap.rows ?? [];
  const inRows = rows.reduce((n, r) => n + r.targets, 0);
  const title = heatmap.by === "group" ? "Group" : heatmap.by === "label" ? (heatmap.label ?? "Label") : "Fleet";
  return (
    <div className="card overflow-x-auto p-4">
      <div role="table" aria-label="Drift by layer" className="grid min-w-max gap-1.5" style={{ gridTemplateColumns: `minmax(10rem, auto) 4.5rem repeat(${LAYER_NUMS.length}, minmax(3.5rem, 1fr))` }}>
        <div role="row" className="contents text-[11px] font-medium uppercase tracking-wider text-slate-500">
          <div role="columnheader" className="self-end pb-1">{title}</div>
          <div role="columnheader" className="self-end pb-1 text-right">Targets</div>
          {LAYER_NUMS.map((l) => (
            <div role="columnheader" key={l} className="self-end pb-1 text-center">
              {LAYERS[l]}
            </div>
          ))}
        </div>
        {rows.map((row) => {
          const label = rowLabel(heatmap, row);
          const cells = new Map(row.cells.map((c) => [c.layer, c]));
          return (
            <div role="row" key={`${row.none ? "n" : row.other ? "o" : "k"}:${row.key}`} className="contents">
              <div role="rowheader" className="flex items-center truncate text-sm text-slate-200" title={label}>
                <span className={row.none || row.other ? "italic text-slate-400" : undefined}>{label}</span>
              </div>
              <div role="cell" className="num flex items-center justify-end text-sm text-slate-400">{row.targets}</div>
              {LAYER_NUMS.map((l) => {
                const c = cells.get(l);
                const pick = onPick && !row.other ? () => onPick({ key: row.none ? "" : row.key, none: !!row.none, layer: LAYER_PARAMS[l] ?? String(l) }) : undefined;
                return (
                  <div role="cell" key={l}>
                    <HeatCell
                      layer={l}
                      value={c?.drifted ?? 0}
                      bucket={shareBucket(row.targets ? (c?.drifted ?? 0) / row.targets : 0)}
                      unknownOnly={!!c && c.drifted === 0 && c.unknownOnly > 0}
                      detail={`${label}, ${cellDetail(c, row.targets)}`}
                      invariantsFailed={c?.invariantsFailed}
                      worstSeverity={c?.worstSeverity}
                      onClick={pick}
                    />
                  </div>
                );
              })}
            </div>
          );
        })}
      </div>
      <HeatmapNotes heatmap={heatmap} inRows={inRows} />
    </div>
  );
}

function HeatmapNotes({ heatmap, inRows }: { heatmap: Heatmap; inRows: number }) {
  const notes: string[] = [];
  if (heatmap.by === "group" && inRows > heatmap.targets - heatmap.invalid) {
    notes.push("A target in several groups is counted in each, so rows add up to more than the fleet.");
  }
  if (heatmap.invalid > 0) {
    notes.push(
      `${heatmap.invalid} target${heatmap.invalid === 1 ? "" : "s"} whose desired state doesn't render ${heatmap.by === "group" ? "aren't in any row" : "show no layer drift"}: filter by "Invalid" to see them.`,
    );
  }
  if (heatmap.truncatedRows > 0) notes.push(`${heatmap.truncatedRows} smaller rows are folded into "(other)".`);
  if (!notes.length) return null;
  return (
    <ul className="mt-3 space-y-1 text-xs text-slate-400">
      {notes.map((n) => (
        <li key={n}>{n}</li>
      ))}
    </ul>
  );
}
