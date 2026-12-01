import { ago, pct } from "./time";

test("ago", () => {
  const now = Date.parse("2026-12-01T12:00:00Z");
  expect(ago(undefined, now)).toBe("never");
  expect(ago("2026-12-01T11:59:50Z", now)).toBe("10s ago");
  expect(ago("2026-12-01T11:55:00Z", now)).toBe("5m ago");
  expect(ago("2026-12-01T09:00:00Z", now)).toBe("3h ago");
  expect(ago("2026-11-28T12:00:00Z", now)).toBe("3d ago");
  expect(ago("2026-12-01T12:00:05Z", now)).toBe("0s ago");
});

test("pct", () => {
  expect(pct(1, 4)).toBe(25);
  expect(pct(1, 0)).toBe(0);
});
