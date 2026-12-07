import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, test, vi } from "vitest";
import type { DriftEntry, StoredReport } from "../lib/driftReport";
import { DriftTargetPage } from "./DriftTarget";

afterEach(() => vi.unstubAllGlobals());

const entry: DriftEntry = {
  layer: 2,
  state: "drifted",
  resource: { agent: "retail/lyon/edge/node-1", kind: "Sysctl", name: "vm.swappiness" },
  path: "value",
  op: "equal",
  expected: "10",
  actual: '60<img src=x onerror="window.pwned=1">',
  from: "os.sysctls[vm.swappiness].value",
  setBy: { scope: "Group eu", file: "groups/eu.yaml", line: 3 },
};

function stored(more: Partial<StoredReport> = {}, entries: DriftEntry[] = [entry]): StoredReport {
  return {
    status: "ok",
    digest: "ab",
    computedAt: "2026-12-07T08:59:00Z",
    changedAt: "2026-12-07T08:00:00Z",
    report: {
      target: { fleet: "retail", site: "lyon", cluster: "edge" },
      engine: 1,
      revision: 7,
      render: "cd",
      agents: [],
      stale: true,
      truncated: 12,
      layers: [{ layer: 2, inSync: 40, drifted: 1, missing: 0, unexpected: 0, unknown: 0, unchecked: 0, invariantsFailed: 1, worstSeverity: "high" }],
      entries,
      invariants: [{ rule: "no-swap", layer: 2, severity: "high", status: "fail", reason: "swap is on", checked: 1 }],
    },
    ...more,
  };
}

function stubHub(report: StoredReport, head = 9) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      let body: unknown = report;
      if (url.includes("/history")) body = { entries: [{ recordedAt: "2026-12-06T09:00:00Z", status: "ok", revision: 6, digest: "aa", layers: [{ layer: 6, drifted: 2, missing: 1, unexpected: 0 }] }] };
      else if (url.includes("/explain")) body = { steps: [{ scope: "Global", action: "set", value: "30" }] };
      else if (url.startsWith("/api/v1/desired/")) body = { revision: { id: head } };
      return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
    }),
  );
  return urls;
}

function show(path: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/drift/:fleet/:site" element={<DriftTargetPage />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

test("a cluster's report: banners, layers, entries, history and the chain", async () => {
  const urls = stubHub(stored());
  const { container } = show("/drift/retail/lyon?cluster=edge");
  expect(await screen.findByRole("table", { name: "Drift items" })).toBeInTheDocument();
  expect(urls).toContain("/api/v1/drift/retail/sites/lyon?cluster=edge");
  expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("lyon/edge");
  const banners = screen.getAllByRole("status").map((b) => b.textContent);
  expect(banners.some((t) => t?.includes("hasn't been heard from recently"))).toBe(true);
  expect(banners.some((t) => t?.includes("12 more aren't shown"))).toBe(true);
  expect(screen.getByRole("img", { name: "OS: 1 drifted, 0 unknown, 40 in sync, 1 invariant failed (high)" })).toHaveTextContent("1");
  expect(screen.getByLabelText("Failed invariants")).toHaveTextContent("no-swap (high): swap is on");

  const row = screen.getAllByRole("row")[1] as HTMLElement;
  expect(row).toHaveTextContent("Sysctl vm.swappiness");
  expect(within(row).getByText(/onerror/)).toBeInTheDocument();
  expect(container.querySelector("tbody img")).toBeNull();
  // No entry has ownership yet (#35): no column for it.
  expect(screen.queryByText("Managed by")).toBeNull();

  expect(await screen.findByText(/revision 9 is newer/)).toBeInTheDocument();
  fireEvent.click(within(row).getByRole("button", { name: "Why?" }));
  expect(await screen.findByText("set")).toBeInTheDocument();
  expect(screen.getByText(/changed after this report/)).toBeInTheDocument();

  expect(await screen.findByText("3 drifted")).toBeInTheDocument();
  expect(urls.some((u) => u.startsWith("/api/v1/drift/retail/sites/lyon/history?cluster=edge&limit=20"))).toBe(true);
});

test("machines outside a cluster, desired state invalid, and an ownership column", async () => {
  const owned = { ...entry, ownership: "helm" };
  const r = stored({ status: "desired-invalid" }, [owned]);
  if (r.report) Object.assign(r.report, { stale: false, truncated: 0, revision: 9 });
  const urls = stubHub(r);
  show("/drift/retail/nice");
  expect(await screen.findByText(/doesn't render/)).toBeInTheDocument();
  expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("nice (machines outside a cluster)");
  expect(urls[0]).toBe("/api/v1/drift/retail/sites/nice");
  expect(screen.getByText("Managed by")).toBeInTheDocument();
  expect(screen.getByText("helm")).toBeInTheDocument();
  expect(screen.queryByText(/hasn't been heard/)).toBeNull();
  expect(screen.queryByText(/is newer/)).toBeNull();
});

test("a missing report is an error, not a crash", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "no drift report" }), { status: 404, headers: { "Content-Type": "application/json" } })));
  show("/drift/retail/gone");
  expect(await screen.findByText(/Couldn't load this/)).toBeInTheDocument();
});
