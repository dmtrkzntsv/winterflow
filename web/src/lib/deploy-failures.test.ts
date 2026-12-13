import { afterEach, describe, expect, it } from "vitest";

import {
  DEPLOY_FAILURE_PREFIX,
  FAILURE_TTL_MS,
  forgetDeployFailures,
  isExpired,
  loadDeployFailures,
  rememberDeployFailure,
} from "@/lib/deploy-failures";

describe("deploy failures", () => {
  afterEach(() => localStorage.clear());

  it("remembers when a failure happened across a reload, never its error, and forgets it once cleared", () => {
    rememberDeployFailure("a1", 1000);
    expect(loadDeployFailures(2000)).toEqual({ a1: { at: 1000 } });
    expect(localStorage.getItem(DEPLOY_FAILURE_PREFIX + "a1")).toBe("1000");
    forgetDeployFailures(["a1"]);
    expect(localStorage.length).toBe(0);
  });

  it("keeps each app under its own key, so two tabs don't overwrite each other", () => {
    rememberDeployFailure("a1", 1000);
    rememberDeployFailure("a2", 2000);
    forgetDeployFailures(["a1"]);
    expect(loadDeployFailures(3000)).toEqual({ a2: { at: 2000 } });
  });

  it("drops, and removes, a failure past the TTL", () => {
    rememberDeployFailure("a1", 1000);
    rememberDeployFailure("a2", 5000);
    const now = 1000 + FAILURE_TTL_MS + 1;
    expect(loadDeployFailures(now)).toEqual({ a2: { at: 5000 } });
    expect(localStorage.getItem(DEPLOY_FAILURE_PREFIX + "a1")).toBeNull();
    expect(isExpired({ at: 1000 }, now)).toBe(true);
    expect(isExpired({ at: 5000 }, now)).toBe(false);
  });

  it("removes the old single key that held error text, and ignores what it can't read", () => {
    localStorage.setItem("winterflow.deployFailures", JSON.stringify({ a1: { error: "pw=secret", at: 1 } }));
    localStorage.setItem(DEPLOY_FAILURE_PREFIX + "a2", "not a number");
    expect(loadDeployFailures()).toEqual({});
    expect(localStorage.getItem("winterflow.deployFailures")).toBeNull();
  });
});
