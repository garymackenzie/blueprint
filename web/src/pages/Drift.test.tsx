import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { afterEach, expect, test, vi } from "vitest";
import { heatmap } from "../lib/drift.testdata";
import { DriftFleetPage, DriftFleetsPage } from "./Drift";

afterEach(() => vi.unstubAllGlobals());

const facets = {
  groups: [{ name: "eu", targets: 10, drifted: 6 }, { name: "asia", targets: 2, drifted: 0 }],
  labels: [{ key: "region", values: [{ value: "eu", targets: 10 }] }],
  truncated: false,
};

const totals = { fleet: "retail", targets: 12, drifted: 7, unknownOnly: 2, failedInvariants: 1, stale: 0, invalid: 1 };

/** Serves the drift API and records what was asked. */
function stubHub(fleets = [totals]) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      const body = url.includes("/heatmap") ? heatmap : url.includes("/facets") ? facets : url === "/api/v1/drift" ? { fleets } : { targets: [] };
      return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
    }),
  );
  return urls;
}

function Where() {
  const l = useLocation();
  return <div data-testid="where">{l.pathname + l.search}</div>;
}

function wrap(path: string, ui: ReactNode = null) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/drift" element={<DriftFleetsPage />} />
          <Route path="/drift/:fleet" element={<DriftFleetPage />} />
        </Routes>
        <Where />
        {ui}
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

test("the page asks with the URL's filter and a click narrows it", async () => {
  const urls = stubHub();
  wrap("/drift/retail?group=asia&label=region%3Deu&stale=true");
  expect(await screen.findByRole("table", { name: "Drift by layer" })).toBeInTheDocument();
  const hm = urls.find((u) => u.includes("/heatmap"));
  expect(hm).toBe("/api/v1/drift/retail/heatmap?group=asia&label=region%3Deu&stale=true&by=group");
  // Facets ignore the picked groups and labels, so the others stay listed.
  expect(urls.find((u) => u.includes("/facets"))).toBe("/api/v1/drift/retail/facets?stale=true");
  expect(screen.getByText("Drifted").parentElement?.parentElement).toHaveTextContent("of 12 targets");

  fireEvent.click(screen.getByRole("button", { name: /^OS: eu,/ }));
  expect(screen.getByTestId("where")).toHaveTextContent("/drift/retail?group=asia&label=region%3Deu&stale=true&group=eu&layer=os");
});

test("filters edit the URL", async () => {
  stubHub();
  wrap("/drift/retail");
  await screen.findByRole("table");
  fireEvent.change(screen.getByLabelText("Rows"), { target: { value: "label:region" } });
  expect(screen.getByTestId("where")).toHaveTextContent("/drift/retail?by=label%3Aregion");
  fireEvent.change(screen.getByLabelText("Add a label"), { target: { value: "region=eu" } });
  fireEvent.click(screen.getByRole("button", { name: /^asia/ }));
  fireEvent.click(screen.getByRole("button", { name: "Invalid" }));
  expect(screen.getByTestId("where")).toHaveTextContent("by=label%3Aregion&label=region%3Deu&group=asia&status=desired-invalid");
  fireEvent.click(screen.getByRole("button", { name: /Clear filters/ }));
  expect(screen.getByTestId("where")).toHaveTextContent(/^\/drift\/retail\?by=label%3Aregion$/);
});

test("one visible fleet goes straight to it", async () => {
  stubHub();
  wrap("/drift");
  expect(await screen.findByRole("table")).toBeInTheDocument();
  expect(screen.getByTestId("where")).toHaveTextContent(/^\/drift\/retail$/);
});

test("several fleets are listed", async () => {
  stubHub([totals, { ...totals, fleet: "lab" }]);
  wrap("/drift");
  expect(await screen.findByRole("link", { name: /lab/ })).toHaveAttribute("href", "/drift/lab");
  expect(screen.getByRole("link", { name: /retail/ })).toHaveTextContent("7 of 12 targets drifted");
});
