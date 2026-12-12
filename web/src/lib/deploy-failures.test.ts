import { afterEach, describe, expect, it } from "vitest";

import {
  DEPLOY_FAILURES_KEY,
  FAILURE_TTL_MS,
  forgetDeployFailures,
  loadDeployFailures,
  rememberDeployFailure,
} from "@/lib/deploy-failures";

describe("deploy failures", () => {
  afterEach(() => localStorage.clear());

  it("remembers failures across a reload and forgets them once cleared", () => {
    rememberDeployFailure("a1", "image not found", 1000);
    expect(loadDeployFailures(2000)).toEqual({ a1: "image not found" });
    forgetDeployFailures(["a1"]);
    expect(localStorage.getItem(DEPLOY_FAILURES_KEY)).toBeNull();
  });

  it("touches only its own app's entry, so two tabs don't overwrite each other", () => {
    rememberDeployFailure("a1", "one", 1000);
    // Another tab (same storage) notes a second app, then clears the first.
    rememberDeployFailure("a2", "two", 2000);
    forgetDeployFailures(["a1"]);
    expect(loadDeployFailures(3000)).toEqual({ a2: "two" });
  });

  it("drops a failure after the TTL", () => {
    rememberDeployFailure("a1", "boom", 1000);
    rememberDeployFailure("a2", "other", 5000);
    expect(loadDeployFailures(1000 + FAILURE_TTL_MS + 1)).toEqual({ a2: "other" });
  });

  it("ignores what it can't read", () => {
    localStorage.setItem(DEPLOY_FAILURES_KEY, "{not json");
    expect(loadDeployFailures()).toEqual({});
    localStorage.setItem(DEPLOY_FAILURES_KEY, JSON.stringify({ a1: { error: 1 }, a2: "x" }));
    expect(loadDeployFailures()).toEqual({});
  });
});
