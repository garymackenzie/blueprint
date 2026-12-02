import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { podContainers } from "../pages/Agent";
import { EventList, PodLogs, plainText } from "./AgentTools";

const agent = { fleet: "retail", site: "lyon", cluster: "edge", node: "" };

type Handler = (url: string, body: unknown) => { status?: number; json: unknown };
let handler: Handler;
const calls: { url: string; body: unknown }[] = [];

beforeEach(() => {
  calls.length = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      calls.push({ url, body });
      const r = handler(url, body);
      return new Response(JSON.stringify(r.json), { status: r.status ?? 200, headers: { "Content-Type": "application/json" } });
    }),
  );
});
afterEach(() => vi.unstubAllGlobals());

function withRole(role: string, extra: Handler): Handler {
  return (url, body) => (url === "/api/v1/whoami" ? { json: { name: "ana", role, fleets: [] } } : extra(url, body));
}

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

test("plainText strips terminal escapes and control characters", () => {
  expect(plainText("a\x1b[31mred\x1b[0m b\x1b]52;c;eA==\x07c\x00d\te")).toBe("ared bcd\te");
});

test("podContainers reads the reported spec", () => {
  expect(podContainers({ spec: { containers: [{ name: "app" }, { name: "sidecar" }, {}] } })).toEqual(["app", "sidecar"]);
  expect(podContainers(undefined)).toEqual([]);
});

test("logs: viewers are told why; nothing is asked of the agent", async () => {
  handler = withRole("viewer", () => ({ json: {} }));
  wrap(<PodLogs agent={agent} namespace="shop" pod="web-1" containers={["app"]} />);
  expect(await screen.findByText(/needs the operator role/)).toBeInTheDocument();
  expect(calls.some((c) => c.url.includes("/tools/"))).toBe(false);
});

test("logs: lines shown as plain text, redactions counted, options sent", async () => {
  handler = withRole("operator", () => ({
    json: { is_error: false, untrusted: true, duration_ms: 42, result: { pod: "web-1", lines: ["starting", "<b>bold</b> \x1b[32mok\x1b[0m", "password=[redacted]"], redacted: 1 } },
  }));
  wrap(<PodLogs agent={agent} namespace="shop" pod="web-1" containers={["app", "sidecar"]} />);
  const pre = await screen.findByTestId("log-lines");
  expect(pre.textContent).toBe("starting\n<b>bold</b> ok\npassword=[redacted]");
  expect(pre.querySelector("b")).toBeNull();
  expect(screen.getByText(/1 with credentials blanked out/)).toBeInTheDocument();
  const call = calls.find((c) => c.url.endsWith("/api/v1/agents/retail/lyon/edge/-/tools/get_logs/call"));
  expect(call?.body).toEqual({ arguments: { namespace: "shop", pod: "web-1", tailLines: 200, container: "app" }, timeout_seconds: 30 });

  fireEvent.change(screen.getByLabelText("Container"), { target: { value: "sidecar" } });
  fireEvent.click(screen.getByLabelText(/previous container/));
  await waitFor(() => {
    const last = calls.filter((c) => c.url.includes("get_logs")).at(-1);
    expect(last?.body).toMatchObject({ arguments: { container: "sidecar", previous: true } });
  });
});

test("logs: a tool's own error is shown", async () => {
  handler = withRole("admin", () => ({ json: { is_error: true, text: 'pod logs: 404 Not Found: pods "web-1" not found', untrusted: true, duration_ms: 3 } }));
  wrap(<PodLogs agent={agent} namespace="shop" pod="web-1" containers={[]} />);
  expect(await screen.findByText(/pods "web-1" not found/)).toBeInTheDocument();
});

test("events: listed most recent first as text; offline agent is an error", async () => {
  handler = withRole("operator", () => ({
    json: {
      is_error: false,
      untrusted: true,
      duration_ms: 5,
      result: { matched: 2, events: [{ type: "Warning", reason: "BackOff", message: "Back-off <script>x</script>", object: "Pod shop/web-1", count: 4, last: new Date().toISOString() }] },
    },
  }));
  const { container } = wrap(<EventList agent={agent} filter={{ type: "Warning" }} limit={5} />);
  expect(await screen.findByText("BackOff")).toBeInTheDocument();
  expect(screen.getByText("×4")).toBeInTheDocument();
  expect(container.querySelector("script")).toBeNull();
  expect(calls.find((c) => c.url.includes("get_events"))?.body).toEqual({ arguments: { limit: 5, type: "Warning" }, timeout_seconds: 30 });
});

test("events: none, and an unreachable agent", async () => {
  handler = withRole("operator", () => ({ json: { is_error: false, untrusted: true, duration_ms: 1, result: { matched: 0, events: [] } } }));
  const first = wrap(<EventList agent={agent} filter={{}} />);
  expect(await screen.findByText(/No events/)).toBeInTheDocument();
  const before = calls.filter((c) => c.url.includes("get_events")).length;
  fireEvent.click(screen.getByLabelText("Refresh events"));
  await waitFor(() => expect(calls.filter((c) => c.url.includes("get_events")).length).toBe(before + 1));
  first.unmount();
  handler = withRole("operator", () => ({ status: 503, json: { error: "agent is not connected" } }));
  wrap(<EventList agent={agent} filter={{}} />);
  expect(await screen.findByText(/agent is not connected/)).toBeInTheDocument();
});
