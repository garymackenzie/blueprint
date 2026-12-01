import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { policyPath } from "../lib/api";
import { PolicyPanel } from "./PolicyPanel";
import { ToolsPanel, toArgs } from "./ToolsPanel";

const agent = { fleet: "retail", site: "lyon", cluster: "edge", node: "" };
type Route = (method: string, url: string, body: unknown) => { status?: number; json: unknown } | undefined;
let route: Route;
let role = "operator";
const calls: { method: string; url: string; body: unknown }[] = [];

beforeEach(() => {
  calls.length = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      calls.push({ method, url, body });
      const r = url === "/api/v1/whoami" ? { json: { name: "ana", role, fleets: [] } } : route(method, url, body);
      return new Response(JSON.stringify(r?.json ?? { error: "not found" }), { status: r ? (r.status ?? 200) : 404, headers: { "Content-Type": "application/json" } });
    }),
  );
});
afterEach(() => vi.unstubAllGlobals());

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>);
}

const toolsJSON = {
  tools: [
    {
      name: "get_logs",
      title: "Pod logs",
      description: "The last lines.",
      read_only: true,
      input_schema: {
        properties: { namespace: { type: "string" }, pod: { type: "string" }, tailLines: { type: "integer" }, previous: { type: "boolean" } },
        required: ["namespace", "pod"],
      },
    },
    { name: "get_cluster_info", read_only: true, input_schema: { properties: {} } },
  ],
};

test("toArgs types values and leaves empty fields out", () => {
  const fields = [
    { name: "pod", type: "string", required: true },
    { name: "tailLines", type: "integer", required: false },
    { name: "previous", type: "boolean", required: false },
    { name: "container", type: "string", required: false },
  ];
  expect(toArgs(fields, { pod: " web-1 ", tailLines: "50", previous: true, container: "" })).toEqual({ pod: "web-1", tailLines: 50, previous: true });
  expect(toArgs(fields, { previous: false })).toEqual({});
  expect(toArgs(fields, { tailLines: "e" })).toEqual({});
});

test("tools: listed, run with a generated form, log lines shown as text", async () => {
  role = "operator";
  route = (method, url) => {
    if (url.endsWith("/tools")) return { json: toolsJSON };
    if (method === "POST" && url.endsWith("/tools/get_logs/call")) {
      return { json: { is_error: false, untrusted: true, duration_ms: 12, text: "2 log lines", result: { lines: ["one", "<i>two</i>"] } } };
    }
    return undefined;
  };
  wrap(<ToolsPanel agent={agent} />);
  fireEvent.click(await screen.findByText("Pod logs"));
  const inputs = screen.getAllByRole("textbox");
  fireEvent.change(inputs[0]!, { target: { value: "shop" } });
  fireEvent.change(inputs[1]!, { target: { value: "web-1" } });
  fireEvent.change(screen.getByRole("spinbutton"), { target: { value: "20" } });
  fireEvent.click(screen.getByRole("button", { name: /Run/ }));
  const answer = await screen.findByTestId("tool-answer");
  expect(answer.textContent).toContain("one\n<i>two</i>");
  expect(answer.querySelector("i")).toBeNull();
  expect(calls.find((c) => c.method === "POST")?.body).toEqual({ arguments: { namespace: "shop", pod: "web-1", tailLines: 20 }, timeout_seconds: 30 });
});

test("tools: viewers can't run; a tool error is shown; none offered", async () => {
  role = "viewer";
  route = (_m, url) => (url.endsWith("/tools") ? { json: toolsJSON } : undefined);
  const v = wrap(<ToolsPanel agent={agent} />);
  fireEvent.click((await screen.findAllByText("get_cluster_info"))[0]!);
  expect(screen.getByRole("button", { name: /Run/ })).toBeDisabled();
  expect(screen.getByText(/needs the operator role/)).toBeInTheDocument();
  v.unmount();

  role = "operator";
  route = (method, url) =>
    url.endsWith("/tools") ? { json: toolsJSON } : method === "POST" ? { json: { is_error: true, text: 'unknown tool "get_cluster_info"', untrusted: true, duration_ms: 1 } } : undefined;
  const o = wrap(<ToolsPanel agent={agent} />);
  fireEvent.click((await screen.findAllByText("get_cluster_info"))[0]!);
  fireEvent.click(screen.getByRole("button", { name: /Run/ }));
  expect(await screen.findByText(/unknown tool/)).toBeInTheDocument();
  o.unmount();

  route = (_m, url) => (url.endsWith("/tools") ? { json: { tools: [] } } : undefined);
  wrap(<ToolsPanel agent={agent} />);
  expect(await screen.findByText("No tools offered")).toBeInTheDocument();
});

test("policyPath for each level", () => {
  expect(policyPath(agent, "fleet")).toBe("/api/v1/tool-policies/retail/-/-/-");
  expect(policyPath(agent, "site")).toBe("/api/v1/tool-policies/retail/lyon/-/-");
  expect(policyPath(agent, "agent")).toBe("/api/v1/tool-policies/retail/lyon/edge/-");
  expect(policyPath({ fleet: "f", site: "s", cluster: "", node: "pi-1" }, "agent")).toBe("/api/v1/tool-policies/f/s/-/pi-1");
});

test("policy: summary with the site lock; admins edit and save at a level", async () => {
  role = "admin";
  route = (method, url) => {
    if (url.endsWith("/tool-policy")) {
      return {
        json: {
          policy: { scope: { fleet: "retail", site: "lyon", level: "site" }, disabled_tools: ["get_events"], allow_read_write: true, updated_by: "bo" },
          source: "site",
          version: 7,
          write_locked: true,
          capabilities: ["mcp", "mcp.write-locked"],
        },
      };
    }
    if (url.endsWith("/tools")) return { json: toolsJSON };
    if (url === "/api/v1/tool-policies?fleet=retail") {
      return {
        json: {
          policies: [
            { scope: { fleet: "retail", level: "fleet" }, disabled_tools: ["get_logs"], allow_read_write: false, updated_by: "ana" },
            { scope: { fleet: "retail", site: "lyon", level: "site" }, disabled_tools: ["get_events"], allow_read_write: true, updated_by: "bo" },
          ],
        },
      };
    }
    if (method === "PUT") return { json: { policy: {}, version: 8 } };
    if (method === "DELETE") return { status: 404, json: { error: "no tool policy there" } };
    return undefined;
  };
  wrap(<PolicyPanel agent={agent} />);
  const summary = await screen.findByTestId("policy-summary");
  expect(summary.textContent).toContain("the site policy, set by bo");
  expect(summary.textContent).toContain("Tools off: get_events");
  expect(summary.textContent).toContain("locks read-write tools off");
  expect(screen.getByText(/The site's lock wins/)).toBeInTheDocument();

  // The site level edits the site's own stored policy: get_events off, read-write on.
  await waitFor(() => expect(screen.getByTestId("editing").textContent).toContain("Editing the site policy, set by bo"));
  expect(screen.getByLabelText("get_events on")).not.toBeChecked();
  expect(screen.getByLabelText("Allow read-write tools")).toBeChecked();
  fireEvent.click(screen.getByLabelText("get_logs on"));
  fireEvent.click(screen.getByLabelText("Allow read-write tools"));
  fireEvent.click(screen.getByRole("button", { name: /Save for this site/ }));
  expect(await screen.findByText(/Saved \(version 8\)/)).toBeInTheDocument();
  const put = calls.find((c) => c.method === "PUT");
  expect(put?.url).toBe("/api/v1/tool-policies/retail/lyon/-/-");
  expect(put?.body).toEqual({ disabled_tools: ["get_events", "get_logs"], allow_read_write: false });

  // Switching to the fleet loads the FLEET's own policy, not the site's.
  fireEvent.click(screen.getByRole("button", { name: "The whole fleet" }));
  await waitFor(() => expect(screen.getByTestId("editing").textContent).toContain("Editing the fleet policy, set by ana"));
  expect(screen.getByLabelText("get_logs on")).not.toBeChecked();
  expect(screen.getByLabelText("get_events on")).toBeChecked();
  expect(screen.getByLabelText("Allow read-write tools")).not.toBeChecked();

  // No agent policy: removing is disabled; the editor starts from the default.
  fireEvent.click(screen.getByRole("button", { name: "This agent" }));
  await waitFor(() => expect(screen.getByTestId("editing").textContent).toContain("no agent policy yet"));
  expect(screen.getByRole("button", { name: /Remove the agent policy/ })).toBeDisabled();
  expect(screen.getByLabelText("get_events on")).toBeChecked();
});

test("policy: the default, read-only for non-admins", async () => {
  role = "operator";
  route = (_m, url) =>
    url.endsWith("/tool-policy") ? { json: { policy: null, source: "default", version: 0, write_locked: false, capabilities: ["mcp"] } } : url.endsWith("/tools") ? { json: toolsJSON } : undefined;
  wrap(<PolicyPanel agent={agent} />);
  expect((await screen.findByTestId("policy-summary")).textContent).toContain("the default: read-only tools on, read-write off");
  expect(calls.some((c) => c.url.startsWith("/api/v1/tool-policies"))).toBe(false);
  expect(screen.getByText(/Admins can change/)).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /Save/ })).toBeNull();
});
