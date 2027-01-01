import { render } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { ProviderIcon } from "./provider-icon";

describe("ProviderIcon", () => {
  it.each(["google", "github", "cloudflare", "apple"])("draws %s's own mark", (id) => {
    const { container } = render(<ProviderIcon id={id} />);
    expect(container.querySelector("svg path")?.getAttribute("fill")).toBe("currentColor");
  });

  it("draws a key for any other provider", () => {
    const { container } = render(<ProviderIcon id="oidc" />);
    expect(container.querySelector("svg.lucide-key-round")).not.toBeNull();
  });
});
