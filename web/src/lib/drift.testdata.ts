// Test data for the drift UI.
import type { Heatmap } from "./drift";

export const heatmap: Heatmap = {
  by: "group",
  targets: 12,
  invalid: 1,
  truncatedRows: 3,
  computedAt: "2026-12-07T09:00:00Z",
  rows: [
    {
      key: "eu",
      targets: 10,
      cells: [
        { layer: 2, drifted: 6, unknownOnly: 1, clean: 3, items: 9, invariantsFailed: 2, worstSeverity: "high" },
        { layer: 6, drifted: 0, unknownOnly: 4, clean: 6, items: 0, invariantsFailed: 0 },
      ],
    },
    { key: "<img src=x onerror=alert(1)>", targets: 2, cells: [] },
    { key: "", none: true, targets: 1, cells: [{ layer: 1, drifted: 1, unknownOnly: 0, clean: 0, items: 1, invariantsFailed: 0 }] },
    { key: "", other: true, targets: 3, cells: [] },
  ],
};
