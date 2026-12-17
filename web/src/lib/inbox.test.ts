import { describe, expect, it } from "vitest";

import { inboxBadge, upToCutoff } from "@/lib/inbox";

describe("inboxBadge", () => {
  it("caps at 99+", () => {
    expect(inboxBadge(3)).toBe("3");
    expect(inboxBadge(99)).toBe("99");
    expect(inboxBadge(100)).toBe("99+");
  });
});

describe("upToCutoff", () => {
  const cutoff = { created_at: "2026-10-13T11:00:00Z", id: "e5" };
  it("orders by time, then id", () => {
    expect(upToCutoff({ created_at: "2026-10-13T10:59:59Z", id: "e9" }, cutoff)).toBe(true);
    expect(upToCutoff({ created_at: "2026-10-13T11:00:00Z", id: "e5" }, cutoff)).toBe(true);
    expect(upToCutoff({ created_at: "2026-10-13T11:00:00Z", id: "e4" }, cutoff)).toBe(true);
    // Same second, arrived later: not archived.
    expect(upToCutoff({ created_at: "2026-10-13T11:00:00Z", id: "e6" }, cutoff)).toBe(false);
    expect(upToCutoff({ created_at: "2026-10-13T11:00:01Z", id: "e1" }, cutoff)).toBe(false);
  });
});
