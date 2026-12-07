import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, test, vi } from "vitest";
import { type DriftFilter, type DriftSummary, LIST_MOST, LIST_PAGE, readFilter } from "../lib/drift";
import { DriftRows } from "./DriftRows";

afterEach(() => vi.unstubAllGlobals());

function summary(site: string, more: Partial<DriftSummary> = {}): DriftSummary {
  return {
    target: { fleet: "retail", site },
    status: "ok",
    digest: "ab",
    layers: [],
    drifted: 0,
    unknown: 0,
    failedInvariants: 0,
    stale: false,
    computedAt: "2026-12-07T09:00:00Z",
    changedAt: "2026-12-07T09:00:00Z",
    ...more,
  };
}

/** Serves pages of n targets, LIST_PAGE at a time, from a cursor. */
function stubList(n: number, first: DriftSummary[] = []) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      const from = Number(new URL(url, "http://hub").searchParams.get("after") || 0);
      const to = Math.min(from + LIST_PAGE, n);
      const targets = Array.from({ length: to - from }, (_, i) => first[from + i] ?? summary(`s${from + i}`));
      return new Response(JSON.stringify({ targets, next: to < n ? String(to) : "" }), { headers: { "Content-Type": "application/json" } });
    }),
  );
  return urls;
}

function show(filter: DriftFilter, total?: number, most?: number) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>
        <DriftRows fleet="retail" filter={filter} total={total} most={most} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

test("rows: target links, badges and a layer strip", async () => {
  const urls = stubList(2, [
    summary("lyon", {
      target: { fleet: "retail", site: "lyon", cluster: "edge" },
      layers: [{ layer: 2, inSync: 1, drifted: 2, missing: 1, unexpected: 0, unknown: 0, unchecked: 0, invariantsFailed: 1, worstSeverity: "critical" }, { layer: 6, inSync: 0, drifted: 0, missing: 0, unexpected: 0, unknown: 3, unchecked: 0, invariantsFailed: 0 }],
      drifted: 3,
      unknown: 3,
      failedInvariants: 1,
      stale: true,
    }),
    summary("<b>nice</b>", { status: "desired-invalid" }),
  ]);
  show(readFilter(new URLSearchParams("group=eu&layer=os")), 2);
  const link = await screen.findByRole("link", { name: "lyon/edge" });
  expect(link).toHaveAttribute("href", "/drift/retail/lyon?cluster=edge");
  expect(urls[0]).toBe("/api/v1/drift/retail?group=eu&layer=os&limit=200");
  const row = link.closest("tr") as HTMLElement;
  expect(within(row).getByText("stale")).toBeInTheDocument();
  expect(within(row).getByRole("img", { name: "OS: lyon/edge, 3 drifted, 1 invariant failed (critical)" })).toHaveTextContent("3");
  expect(within(row).getByRole("img", { name: /^Workloads: lyon\/edge, 0 drifted, 3 unknown/ })).toHaveTextContent("?");
  // Site names are cluster data: shown as text, never markup.
  expect(screen.getByRole("link", { name: "<b>nice</b>" }).closest("tr")).toHaveTextContent("desired state invalid");
  expect(screen.getByText("Showing 2 of 2 targets")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /Load/ })).toBeNull();
});

test("load more follows the cursor and stops at the cap", async () => {
  const most = 3 * LIST_PAGE;
  const urls = stubList(most + 10);
  show(readFilter(new URLSearchParams()), most + 10, most);
  await screen.findByText(`Showing ${LIST_PAGE} of 610 targets`);
  fireEvent.click(screen.getByRole("button", { name: `Load ${LIST_PAGE} more` }));
  await screen.findByText(`Showing ${2 * LIST_PAGE} of 610 targets`);
  expect(urls[1]).toContain("after=200");
  fireEvent.click(screen.getByRole("button", { name: `Load ${LIST_PAGE} more` }));
  await screen.findByText(`Showing ${most} of 610 targets`);
  expect(screen.queryByRole("button", { name: /Load/ })).toBeNull();
  expect(screen.getByText(/600 targets at most: narrow the filter/)).toBeInTheDocument();
  expect(LIST_MOST).toBe(5000);
});

test("no rows", async () => {
  stubList(0);
  show(readFilter(new URLSearchParams()));
  expect(await screen.findByText("No targets match")).toBeInTheDocument();
});
