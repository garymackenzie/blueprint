import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import type { Agent } from "../lib/api";
import { PathBadge, RelayPanel, refName } from "./Relay";

const agent: Agent = {
  fleet: "retail",
  site: "lyon",
  cluster: "edge",
  node: "n1",
  mode: "node",
  status: "online",
  generation: 1,
  syncing: false,
  resources: 3,
};

test("path badges say how each agent reaches the hub", () => {
  const { rerender, container } = render(<PathBadge agent={{ ...agent, path: "relayed", via: { cluster: "edge" } }} />);
  expect(screen.getByText("Relayed")).toBeTruthy();
  expect(screen.getByText("via edge")).toBeTruthy();
  rerender(<PathBadge agent={{ ...agent, path: "vouched", via: { cluster: "edge" } }} />);
  expect(screen.getByText("Vouched").closest("span")?.getAttribute("title")).toMatch(/not authenticated end to end/);
  rerender(<PathBadge agent={{ ...agent, path: "direct" }} />);
  expect(screen.getByText("Direct")).toBeTruthy();
  expect(screen.queryByText(/via/)).toBeNull();
  rerender(<PathBadge agent={agent} />);
  expect(container.textContent).toBe("");
});

test("the relay panel shows the relay and the trust mode", () => {
  const { rerender } = render(
    <RelayPanel relay={{ agent: { cluster: "edge" }, mode: "cluster", trust: "blind", epoch: 1, since: new Date().toISOString() }} />,
  );
  expect(screen.getByText(/Relay: edge/)).toBeTruthy();
  expect(screen.getByText("Blind relay")).toBeTruthy();
  rerender(
    <RelayPanel relay={{ agent: { cluster: "edge" }, mode: "cluster", trust: "trusted", epoch: 2, since: new Date().toISOString(), lost: true }} />,
  );
  expect(screen.getByText("Trusted relay")).toBeTruthy();
  expect(screen.getByText(/relay lost/)).toBeTruthy();
  rerender(<RelayPanel relay={{ trust: "blind", epoch: 3, since: new Date().toISOString() }} />);
  expect(screen.getByText(/No relay/)).toBeTruthy();
  expect(refName({ node: "n2", cluster: "edge" })).toBe("n2");
});
