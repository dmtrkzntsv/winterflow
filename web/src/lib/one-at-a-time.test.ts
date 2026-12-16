import { describe, expect, it } from "vitest";

import { oneAtATime } from "@/lib/one-at-a-time";

describe("oneAtATime", () => {
  it("runs one call at a time and one more after asks that came meanwhile", async () => {
    let calls = 0;
    let open = 0;
    let most = 0;
    const releases: (() => void)[] = [];
    const ask = oneAtATime(async () => {
      calls++;
      open++;
      most = Math.max(most, open);
      await new Promise<void>((r) => releases.push(r));
      open--;
    });
    const first = ask();
    const later = [ask(), ask(), ask()];
    expect(calls).toBe(1);
    releases.shift()!();
    await first;
    await Promise.resolve();
    expect(calls).toBe(2);
    releases.shift()!();
    await Promise.all(later);
    expect(calls).toBe(2);
    expect(most).toBe(1);
    // Quiet again: the next ask starts at once.
    const next = ask();
    expect(calls).toBe(3);
    releases.shift()!();
    await next;
  });

  it("goes on after a failed call", async () => {
    let calls = 0;
    const ask = oneAtATime(async () => {
      calls++;
      if (calls === 1) throw new Error("down");
    });
    await ask();
    await ask();
    expect(calls).toBe(2);
  });
});
