import { afterEach, describe, expect, it, vi } from "vitest";

import { WaitTimeoutError, type Notification } from "@/context/notifications-context-base";
import {
  answerLost,
  getSettings,
  problemPath,
  sectionProblems,
  shortensRetention,
  updateSettings,
  type Problem,
} from "@/lib/server-settings";
import { fakeAPI } from "@/test/fake-api";

const INGRESS = { enabled: true, acme_email: "", rate_limit_rps: 50, rate_limit_burst: 100, trusted_proxies: [] };

describe("server settings", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends whole sections, each server section with its base", async () => {
    const api = fakeAPI({ "/api/v1/server/update-settings": { request_id: "r1" } });
    const waitFor = vi.fn(async () => ({ status: 0, payload: { settings: { exec: {} } } }) as Notification);
    await updateSettings(waitFor, "s1", { ingress: INGRESS }, { ingress: "b-ing", backups: "b-bak", exec: "b-exec" });
    expect(api.posted("/api/v1/server/update-settings")[0]).toEqual({ server_id: "s1", ingress: INGRESS, bases: { ingress: "b-ing" } });
    expect(waitFor).toHaveBeenCalledWith("r1", 120_000);
  });

  it("sends exec without a base, as older agents know none", async () => {
    const api = fakeAPI({ "/api/v1/server/update-settings": { request_id: "r1" } });
    const exec = { timeout_seconds: 60, output_bytes: 1 << 20, per_app: 5, per_server: 50 };
    await updateSettings(async () => ({ status: 0, payload: {} }) as Notification, "s1", { exec }, { exec: "b" });
    expect(api.posted("/api/v1/server/update-settings")[0]).toEqual({ server_id: "s1", exec });
  });

  it("carries the agent's refusal text as is", async () => {
    fakeAPI({ "/api/v1/server/update-settings": { request_id: "r1" } });
    const stale = "These settings were changed meanwhile. Reload and try again.";
    await expect(
      updateSettings(async () => ({ status: 1, error: stale }) as Notification, "s1", { backups: { retention_days: 3 } }, {}),
    ).rejects.toThrow(stale);
  });

  it("reads an answer with what it may leave out filled in", async () => {
    fakeAPI({ "/api/v1/server/get-settings": { settings: { exec: { per_app: 5 } }, updated_at: null } });
    expect(await getSettings("s1")).toEqual({
      settings: { exec: { per_app: 5 } },
      problems: [],
      bases: {},
      ingress: null,
      monitoring: null,
      updated_at: null,
    });
  });

  it("tells a lost answer from a refusal", async () => {
    expect(answerLost(new WaitTimeoutError())).toBe(true);
    // How a save failed: the API's status, a broken connection, the agent's answer.
    const failure = async (api: unknown, agent: Partial<Notification> = { status: 0 }) => {
      if (api instanceof TypeError) vi.stubGlobal("fetch", vi.fn(async () => Promise.reject(api)));
      else fakeAPI({ "/api/v1/server/update-settings": api });
      const waitFor = vi.fn(async () => agent as Notification);
      return updateSettings(waitFor, "s1", { ingress: INGRESS }, {}).then(
        () => null,
        (e: unknown) => e,
      );
    };
    const status = (n: number) => Object.assign(new Error("no"), { status: n });
    expect(answerLost(await failure(status(503)))).toBe(true);
    expect(answerLost(await failure(status(500)))).toBe(true);
    expect(answerLost(await failure(new TypeError("Failed to fetch")))).toBe(true);
    expect(answerLost(await failure({ request_id: "r" }, { status: 1, error: "failed to deliver command to agent" }))).toBe(true);
    expect(answerLost(await failure(status(400)))).toBe(false);
    expect(answerLost(await failure(status(403)))).toBe(false);
    const refused = await failure({ request_id: "r" }, { status: 1, error: "These settings were changed meanwhile. Reload and try again." });
    expect(refused).toBeInstanceOf(Error);
    expect(answerLost(refused)).toBe(false);
  });

  it("opens Domains for ingress problems and the Agent page for the rest", () => {
    expect(problemPath("s1", "ingress")).toBe("/server/s1/settings/domains");
    expect(problemPath("s1", "backups")).toBe("/server/s1/settings/agent");
    expect(problemPath("s1", "file")).toBe("/server/s1/settings/agent");
  });

  it("opens the organization's Cloudflare page for tunnel problems", () => {
    expect(problemPath("s1", "tunnel")).toBe("/settings/cloudflare");
  });

  it("lists a section's problems, errors before warnings before notes", () => {
    const p = (id: string, section: string, severity: Problem["severity"]): Problem => ({ id, section, severity, message: id });
    const all = [p("a", "ingress", "info"), p("b", "ingress", "warning"), p("c", "backups", "error"), p("d", "ingress", "error"), p("e", "ingress", "warning")];
    expect(sectionProblems(all, "ingress").map((x) => x.id)).toEqual(["d", "b", "e", "a"]);
  });

  it("asks before shortening retention, also from no limit", () => {
    expect(shortensRetention(180, 30)).toBe(true);
    expect(shortensRetention(0, 30)).toBe(true);
  });

  it("does not ask when lengthening or removing the limit", () => {
    expect(shortensRetention(30, 180)).toBe(false);
    expect(shortensRetention(30, 30)).toBe(false);
    expect(shortensRetention(30, 0)).toBe(false);
    expect(shortensRetention(0, 0)).toBe(false);
  });
});
