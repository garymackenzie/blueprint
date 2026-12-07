import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { heatmap } from "../lib/drift.testdata";
import { DriftHeatmap } from "./DriftHeatmap";
import { countBucket, HeatCell, shareBucket } from "./HeatCell";

test("buckets: share of targets and count of items", () => {
  expect([0, 0.01, 0.1, 0.3, 0.9].map(shareBucket)).toEqual([0, 1, 2, 3, 4]);
  expect([0, 1, 3, 10, 50].map(countBucket)).toEqual([0, 1, 2, 3, 4]);
});

test("a cell says it in words, hatches unknown-only and marks failed invariants", () => {
  const { rerender } = render(<HeatCell layer={2} value={6} bucket={4} unknownOnly={false} detail="6 of 10 drifted" invariantsFailed={2} worstSeverity="high" />);
  const cell = screen.getByRole("img");
  expect(cell).toHaveAccessibleName("OS: 6 of 10 drifted, 2 invariants failed (high)");
  expect(cell).toHaveTextContent("6");
  expect(screen.getByTestId("invariant-marker").className).toMatch(/orange/);

  rerender(<HeatCell layer={6} value={0} bucket={0} unknownOnly detail="4 unknown" />);
  const unknown = screen.getByRole("img");
  expect(unknown).toHaveTextContent("?");
  expect(unknown.style.backgroundImage).toContain("repeating-linear-gradient");
  expect(screen.queryByTestId("invariant-marker")).toBeNull();
});

test("the heatmap: rows, notes, and cluster text rendered as text", () => {
  const pick = vi.fn();
  const { container } = render(<DriftHeatmap heatmap={heatmap} onPick={pick} />);
  const rows = screen.getAllByRole("row");
  expect(rows).toHaveLength(5);
  expect(within(rows[1] as HTMLElement).getByRole("rowheader")).toHaveTextContent("eu");
  expect(screen.getByText("<img src=x onerror=alert(1)>")).toBeInTheDocument();
  expect(container.querySelector("img")).toBeNull();
  expect(screen.getByText("(no group)")).toBeInTheDocument();
  expect(screen.getByText("(other)")).toBeInTheDocument();
  expect(screen.getByText(/counted in each/)).toBeInTheDocument();
  expect(screen.getByText(/1 target whose desired state doesn't render/)).toBeInTheDocument();
  expect(screen.getByText(/3 smaller rows/)).toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: /^OS: eu, 6 of 10 drifted, 1 unknown/ }));
  expect(pick).toHaveBeenCalledWith({ key: "eu", none: false, layer: "os" });
  fireEvent.click(screen.getByRole("button", { name: /^Firmware: \(no group\)/ }));
  expect(pick).toHaveBeenLastCalledWith({ key: "", none: true, layer: "firmware" });
  // "(other)" folds many rows: there's nothing to narrow to.
  expect(within(rows[4] as HTMLElement).queryAllByRole("button")).toHaveLength(0);
});

