import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { ExplainChain } from "./ExplainChain";
import { lineDiff, ValueDiff } from "./ValueDiff";

afterEach(() => vi.unstubAllGlobals());

test("lineDiff keeps common lines and marks the rest", () => {
  expect(lineDiff(["a", "b", "c"], ["a", "x", "c", "d"])).toEqual([
    { kind: "same", text: "a" },
    { kind: "del", text: "b" },
    { kind: "add", text: "x" },
    { kind: "same", text: "c" },
    { kind: "add", text: "d" },
  ]);
  expect(lineDiff([], ["a"])).toEqual([{ kind: "add", text: "a" }]);
});

test("scalars: the op, the values, and absent for null", () => {
  const { rerender } = render(<ValueDiff expected="1.31" actual="1.29" op="version" />);
  expect(screen.getByText(/want version/).parentElement).toHaveTextContent("want version 1.31");
  expect(screen.getByText("1.29")).toBeInTheDocument();
  rerender(<ValueDiff expected={10} actual={null} />);
  expect(screen.getByText("found").parentElement).toHaveTextContent("found absent");
  expect(screen.queryByText(/Cut at 1 KiB/)).toBeNull();
  rerender(<ValueDiff expected="a" actual="b" truncated />);
  expect(screen.getByText(/Cut at 1 KiB/)).toBeInTheDocument();
});

test("objects diff line by line", () => {
  render(<ValueDiff expected={{ a: 1, b: 2 }} actual={{ a: 1, b: 3 }} />);
  const pre = screen.getByLabelText("Expected against found");
  expect(pre).toHaveTextContent('- "b": 2');
  expect(pre).toHaveTextContent('+ "b": 3');
  expect(pre).toHaveTextContent('"a": 1');
});

test("agent values render as text, never markup", () => {
  const evil = '<img src=x onerror="window.pwned=1"><script>window.pwned=1</script>';
  const { container } = render(
    <>
      <ValueDiff expected="safe" actual={evil} />
      <ValueDiff expected={"a\nb"} actual={`a\n${evil}`} />
    </>,
  );
  expect(container.querySelector("img, script")).toBeNull();
  expect(screen.getAllByText(evil, { exact: false }).length).toBeGreaterThan(0);
  expect((window as unknown as { pwned?: number }).pwned).toBeUndefined();
});

test("the chain is fetched on a click and warns when the report is behind", async () => {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      const steps = [
        { scope: "Global", file: "global.yaml", line: 4, action: "set", value: 10 },
        { scope: "Group eu", file: "groups/eu.yaml", line: 2, action: "override", value: "<b>20</b>" },
      ];
      return new Response(JSON.stringify({ steps }), { headers: { "Content-Type": "application/json" } });
    }),
  );
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <ExplainChain target={{ fleet: "retail", site: "lyon", cluster: "edge" }} path="os.sysctls[vm.swappiness].value" setBy={{ scope: "Group eu", file: "groups/eu.yaml", line: 2 }} behind />
    </QueryClientProvider>,
  );
  expect(screen.getByText("Group eu · groups/eu.yaml:2")).toBeInTheDocument();
  expect(urls).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", { name: "Why?" }));
  expect(await screen.findByText("override")).toBeInTheDocument();
  expect(urls[0]).toBe("/api/v1/desired/retail/sites/lyon/explain?cluster=edge&path=os.sysctls%5Bvm.swappiness%5D.value");
  expect(screen.getByText("<b>20</b>")).toBeInTheDocument();
  expect(screen.getByText(/changed after this report/)).toBeInTheDocument();
});
