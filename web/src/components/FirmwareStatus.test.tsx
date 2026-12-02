import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { FirmwareStatusLine, FirmwareStatusView } from "./FirmwareStatus";

const agent = { fleet: "retail", site: "lyon", cluster: "", node: "pi-1" };

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

afterEach(() => vi.unstubAllGlobals());

test("available: vendor, model, BMC firmware and component count", () => {
  render(<FirmwareStatusView status={{ state: "available", vendor: "HPE", model: "ProLiant DL360 Gen11", componentCount: 8, bmc: { model: "iLO 6", firmwareVersion: "iLO 6 v1.68" } }} />);
  expect(screen.getByRole("status")).toHaveTextContent("HPE ProLiant DL360 Gen11 · iLO 6 v1.68 · 8 firmware components");
});

test("available on Dell: the BMC version is labelled", () => {
  render(<FirmwareStatusView status={{ state: "available", vendor: "Dell", model: "PowerEdge R660", componentCount: 8, bmc: { model: "16G Monolithic", firmwareVersion: "7.10.70.00" } }} />);
  expect(screen.getByRole("status")).toHaveTextContent("Dell PowerEdge R660 · BMC 7.10.70.00 · 8 firmware components");
});

test("not available is a plain fact, not an error", () => {
  render(<FirmwareStatusView status={{ state: "not-available", reason: "no-bmc", message: "no SMBIOS" }} />);
  const s = screen.getByRole("status");
  expect(s).toHaveTextContent("Firmware not available: this machine has no BMC");
  expect(s).toHaveAttribute("data-state", "not-available");
  expect(s.className).not.toMatch(/amber|red/);
  expect(s).not.toHaveTextContent("no SMBIOS");
});

test("degraded says why, with the detail, in amber", () => {
  render(<FirmwareStatusView status={{ state: "degraded", reason: "host-interface-managed-elsewhere", message: "dial tcp 169.254.1.1:443: no route to host" }} />);
  const s = screen.getByRole("status");
  expect(s).toHaveTextContent("another network manager looks after the BMC's link");
  expect(s).toHaveTextContent("no route to host");
  expect(s.className).toMatch(/amber/);
});

test("an unknown reason is shown as is", () => {
  render(<FirmwareStatusView status={{ state: "degraded", reason: "something-new" }} />);
  expect(screen.getByRole("status")).toHaveTextContent("Firmware couldn't be read: something-new");
});

test("the line fetches the agent's FirmwareStatus", async () => {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      return new Response(JSON.stringify({ resource: {}, body: { state: "not-available", reason: "no-bmc" } }), { headers: { "Content-Type": "application/json" } });
    }),
  );
  wrap(<FirmwareStatusLine agent={agent} />);
  expect(await screen.findByText("Firmware not available: this machine has no BMC")).toBeInTheDocument();
  expect(urls[0]).toContain("/api/v1/agents/retail/lyon/-/pi-1/resource?");
  expect(urls[0]).toContain("kind=FirmwareStatus");
  expect(urls[0]).toContain("name=firmware");
});

test("the line shows nothing for an agent without a firmware layer", async () => {
  const fetch = vi.fn(async () => new Response(JSON.stringify({ error: "not found" }), { status: 404, headers: { "Content-Type": "application/json" } }));
  vi.stubGlobal("fetch", fetch);
  const { container } = wrap(<FirmwareStatusLine agent={agent} />);
  await waitFor(() => expect(fetch).toHaveBeenCalled());
  expect(container).toBeEmptyDOMElement();
});
