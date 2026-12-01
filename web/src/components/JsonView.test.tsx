import { render } from "@testing-library/react";
import { JsonView } from "./JsonView";

test("renders untrusted values as text, never HTML", () => {
  const { container } = render(<JsonView value={{ name: "<img src=x onerror=alert(1)>", token: "[redacted hmac:00]", n: 3, ok: true, list: [], obj: {} }} />);
  expect(container.querySelector("img")).toBeNull();
  expect(container.textContent).toContain('"<img src=x onerror=alert(1)>"');
  expect(container.textContent).toContain("[redacted hmac:00]");
});
