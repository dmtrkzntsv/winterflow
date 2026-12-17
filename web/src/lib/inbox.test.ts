import { describe, expect, it } from "vitest";

import { inboxBadge } from "@/lib/inbox";

describe("inboxBadge", () => {
  it("caps at 99+", () => {
    expect(inboxBadge(3)).toBe("3");
    expect(inboxBadge(99)).toBe("99");
    expect(inboxBadge(100)).toBe("99+");
  });
});
