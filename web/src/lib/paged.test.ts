import { act, renderHook } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { PAGE_SIZE, resultCount, usePaged } from "@/lib/paged";

const items = Array.from({ length: 60 }, (_, i) => i);

describe("usePaged", () => {
  it("shows a page, adds a page per showMore, and starts over on a new key", () => {
    const { result, rerender } = renderHook(({ list, key }) => usePaged(list, key), { initialProps: { list: items, key: "" } });
    expect(result.current.visible).toHaveLength(PAGE_SIZE);
    expect(result.current.hasMore).toBe(true);
    act(() => result.current.showMore());
    expect(result.current.visible).toHaveLength(48);
    // A refreshed list under the same key keeps what was opened.
    rerender({ list: [...items], key: "" });
    expect(result.current.visible).toHaveLength(48);
    act(() => result.current.showMore());
    expect(result.current.visible).toHaveLength(60);
    expect(result.current.hasMore).toBe(false);
    rerender({ list: items, key: "wiki" });
    expect(result.current.visible).toHaveLength(PAGE_SIZE);
    // Back to the earlier query starts over too.
    rerender({ list: items, key: "" });
    expect(result.current.visible).toHaveLength(PAGE_SIZE);
  });
});

describe("resultCount", () => {
  it("counts templates, or matches while searching", () => {
    expect(resultCount(293, "")).toBe("293 templates");
    expect(resultCount(1, " ")).toBe("1 template");
    expect(resultCount(12, " wiki ")).toBe("12 matches for “wiki”");
    expect(resultCount(1, "wiki")).toBe("1 match for “wiki”");
  });
});
