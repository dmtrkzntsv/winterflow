import { afterEach, describe, expect, it, vi } from "vitest";

import commandSource from "../../../internal/domain/command/app.go?raw";
import appbaseSource from "../../../internal/infra/orchestrator/docker_compose/appbase.go?raw";
import { APP_CREATED_TEXT, appSaves, isAppCreated, isStaleApp, STALE_APP_TEXT } from "@/lib/app-saves";

describe("appSaves", () => {
  it("gives every save its own id and names the ones before it", () => {
    const saves = appSaves({ base: "b1" });
    const first = saves.next();
    const second = saves.next();
    const third = saves.next();
    expect(first).toEqual({ base: "b1", save_id: expect.any(String), after: [] });
    expect(second).toEqual({ base: "b1", save_id: expect.any(String), after: [first.save_id] });
    expect(third.after).toEqual([first.save_id, second.save_id]);
    expect(new Set([first.save_id, second.save_id, third.save_id]).size).toBe(3);
  });

  it("names the newest 50 at most, which is all the API takes", () => {
    const saves = appSaves({ base: "b1" });
    const ids = Array.from({ length: 51 }, () => saves.next().save_id);
    expect(saves.next().after).toEqual(ids.slice(-50));
    expect(commandSource).toContain("MaxSaveAfter = 50");
  });

  it("sends no base when the agent answered none", () => {
    expect(appSaves({ base: undefined }).next()).not.toHaveProperty("base");
    expect(appSaves({ base: "" }).next()).not.toHaveProperty("base");
  });
});

describe("isStaleApp", () => {
  it("recognizes the agent's refusal, pinned to the Go source", () => {
    expect(commandSource).toContain(`StaleAppText = "${STALE_APP_TEXT}"`);
    expect(isStaleApp(STALE_APP_TEXT)).toBe(true);
    expect(isStaleApp("disk full")).toBe(false);
  });
});

describe("isAppCreated", () => {
  it("recognizes the agent's refusal, pinned to the Go source", () => {
    expect(appbaseSource).toContain('errors.New("' + APP_CREATED_TEXT);
    expect(isAppCreated("This app was already created. Open it to change it.")).toBe(true);
    expect(isAppCreated("disk full")).toBe(false);
  });
});

describe("the ids on a plain http address", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("needs no crypto.randomUUID", () => {
    const real = globalThis.crypto;
    vi.stubGlobal("crypto", { getRandomValues: real.getRandomValues.bind(real) });
    expect(crypto.randomUUID).toBeUndefined();
    expect(appSaves({}).next().save_id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  });
});
