import { afterEach, describe, expect, it } from "vitest";

import { DEPLOY_FAILURES_KEY, FAILURE_TTL_MS, loadDeployFailures, saveDeployFailures } from "@/lib/deploy-failures";

describe("deploy failures", () => {
  afterEach(() => localStorage.clear());

  it("remembers failures across a reload and forgets them once cleared", () => {
    saveDeployFailures({ a1: "image not found" }, 1000);
    expect(loadDeployFailures(2000)).toEqual({ a1: "image not found" });
    saveDeployFailures({}, 3000);
    expect(localStorage.getItem(DEPLOY_FAILURES_KEY)).toBeNull();
  });

  it("keeps when a failure was first seen, and drops it after the TTL", () => {
    saveDeployFailures({ a1: "boom" }, 1000);
    saveDeployFailures({ a1: "boom", a2: "other" }, 5000);
    expect(loadDeployFailures(1000 + FAILURE_TTL_MS + 1)).toEqual({ a2: "other" });
  });

  it("ignores what it can't read", () => {
    localStorage.setItem(DEPLOY_FAILURES_KEY, "{not json");
    expect(loadDeployFailures()).toEqual({});
    localStorage.setItem(DEPLOY_FAILURES_KEY, JSON.stringify({ a1: { error: 1 }, a2: "x" }));
    expect(loadDeployFailures()).toEqual({});
  });
});
