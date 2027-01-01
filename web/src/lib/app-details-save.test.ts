import { beforeEach, describe, expect, it, vi } from "vitest";

import type { AppDetailPayload } from "@/context/apps-context-base";
import { saveAppDetails, type AppDetailsDeps } from "@/lib/app-details-save";
import { DEFAULT_APP_COLOR } from "@/lib/app-look";
import { STALE_APP_TEXT } from "@/lib/app-saves";
import { ENCRYPTED } from "@/lib/ecies";

const detail: AppDetailPayload = {
  base: "b0",
  app: {
    app_id: "a1",
    config: btoa(
      JSON.stringify({ name: "Shop", description: "Old", icon: "store", color: "#112233", files: [{ filename: "compose.yml" }], variables: [] }),
    ),
    files: [{ name: "compose.yml", content: btoa("services: {}\n") }],
    variables: [],
  },
  revision: 1,
  available_revisions: null,
};
const before = { name: "Shop", icon: "store", color: "#112233", description: "Old" };

let mocks: {
  rename: ReturnType<typeof vi.fn>;
  getApp: ReturnType<typeof vi.fn>;
  getRevisions: ReturnType<typeof vi.fn>;
  getPublicKey: ReturnType<typeof vi.fn>;
  saveApp: ReturnType<typeof vi.fn>;
};
let deps: AppDetailsDeps;
function makeDeps(revisions = { current: "bbb", deployed: "bbb", revisions: [] }) {
  mocks = {
    rename: vi.fn(async () => "b1"),
    getApp: vi.fn(async () => detail),
    getRevisions: vi.fn(async () => revisions),
    getPublicKey: vi.fn(async () => "K"),
    saveApp: vi.fn(async () => []),
  };
  deps = mocks as unknown as AppDetailsDeps;
}

// fakeAgent keeps one app and refuses a change based on an older read, as
// the agent does.
function fakeAgent() {
  let n = 0;
  let config = JSON.parse(atob(detail.app.config)) as Record<string, unknown>;
  const base = () => `b${n}`;
  const change = (from: string | undefined, next: Record<string, unknown>) => {
    if (from !== base()) throw new Error(STALE_APP_TEXT);
    config = { ...config, ...next };
    n++;
  };
  const deps = {
    getApp: async () => ({ ...detail, base: base(), app: { ...detail.app, config: btoa(JSON.stringify(config)) } }),
    rename: async (_: string, name: string, from?: string) => {
      change(from, { name });
      return base();
    },
    saveApp: async (body: { base?: string; config: unknown }) => {
      change(body.base, body.config as Record<string, unknown>);
      return [];
    },
    getRevisions: async () => ({ current: "b", deployed: "b", revisions: [] }),
    getPublicKey: async () => "K",
  } as AppDetailsDeps;
  return { deps, base, config: () => config };
}

const saved = () => mocks.saveApp.mock.calls[0][0] as { draft: boolean; config: Record<string, unknown>; files: { name: string }[] };

describe("saveAppDetails", () => {
  beforeEach(() => makeDeps());

  it("renames through the rename route alone when only the name changed", async () => {
    expect(await saveAppDetails(deps, "a1", "b0", before, { ...before, name: "  Store " }, true)).toEqual({ renamed: true, saved: "none" });
    expect(mocks.rename).toHaveBeenCalledWith("a1", "Store", "b0");
    expect(mocks.saveApp).not.toHaveBeenCalled();
  });

  it("saves a running app's new colour with its files, and redeploys it", async () => {
    expect(await saveAppDetails(deps, "a1", "b0", before, { ...before, color: "#ff0000" }, true)).toEqual({ renamed: false, saved: "deployed" });
    expect(mocks.rename).not.toHaveBeenCalled();
    expect(saved().draft).toBe(false);
    expect(saved().config).toMatchObject({ name: "Shop", color: "#ff0000", icon: "store", description: "Old" });
    expect(saved().files.map((f) => f.name)).toEqual(["compose.yml"]);
  });

  it("keeps the change as a draft for a stopped app: a colour never starts it", async () => {
    expect((await saveAppDetails(deps, "a1", "b0", before, { ...before, description: "New" }, false)).saved).toBe("draft");
    expect(saved().draft).toBe(true);
    expect(saved().config).toMatchObject({ description: "New" });
  });

  it("keeps the change as a draft beside undeployed changes: it never deploys them", async () => {
    makeDeps({ current: "ccc", deployed: "bbb", revisions: [] });
    expect((await saveAppDetails(deps, "a1", "b0", before, { ...before, icon: "cart" }, true)).saved).toBe("draft");
    expect(saved().draft).toBe(true);
  });

  it("saves with the base the rename answered, under the new name", async () => {
    await saveAppDetails(deps, "a1", "b0", before, { ...before, name: "Store", color: "#ff0000" }, true);
    expect(mocks.saveApp).toHaveBeenCalledWith(expect.objectContaining({ base: "b1", save_id: expect.any(String), after: [] }));
    expect(saved().config).toMatchObject({ name: "Store", color: "#ff0000" });
  });

  it("stops before changing anything when the app is no longer the one the form was filled from", async () => {
    await expect(saveAppDetails(deps, "a1", "older", before, { ...before, name: "Store", color: "#ff0000" }, true)).rejects.toThrow(STALE_APP_TEXT);
    expect(mocks.rename).not.toHaveBeenCalled();
    expect(mocks.saveApp).not.toHaveBeenCalled();
  });

  it("refuses the second of two forms that change the same field", async () => {
    const agent = fakeAgent();
    await saveAppDetails(agent.deps, "a1", "b0", before, { ...before, color: "#ff0000" }, true);
    await expect(saveAppDetails(agent.deps, "a1", "b0", before, { ...before, color: "#00ff00" }, true)).rejects.toThrow(STALE_APP_TEXT);
    expect(agent.config()).toMatchObject({ color: "#ff0000" });
  });

  it("refuses a change when the app was renamed elsewhere in between, also while it runs", async () => {
    const agent = fakeAgent();
    await agent.deps.rename("a1", "Elsewhere", "b0");
    await expect(saveAppDetails(agent.deps, "a1", "b0", before, { ...before, name: "Store", icon: "cart" }, true)).rejects.toThrow(STALE_APP_TEXT);
    expect(agent.config()).toMatchObject({ name: "Elsewhere", icon: "store" });
    // Between the form's own rename and its save.
    const late = fakeAgent();
    const getRevisions = async () => {
      await late.deps.rename("a1", "Elsewhere", late.base());
      return { current: "b", deployed: "b", revisions: [] };
    };
    await expect(saveAppDetails({ ...late.deps, getRevisions }, "a1", "b0", before, { ...before, name: "Store", icon: "cart" }, true)).rejects.toThrow(STALE_APP_TEXT);
    expect(late.config()).toMatchObject({ name: "Elsewhere", icon: "store" });
  });

  it("without a read, goes on only while the fields it changes are stored as the form showed them", async () => {
    await saveAppDetails(deps, "a1", null, before, { ...before, name: "Store" }, true);
    expect(mocks.rename).toHaveBeenCalledWith("a1", "Store", "b0");
    await expect(saveAppDetails(deps, "a1", null, { ...before, name: "Shop 1" }, { ...before, name: "Store" }, true)).rejects.toThrow(STALE_APP_TEXT);
    expect(mocks.rename).toHaveBeenCalledTimes(1);
  });

  it("without a read, notices a value cleared elsewhere, but not a colour that was never set", async () => {
    const withConfig = (config: object) => ({ ...detail, app: { ...detail.app, config: btoa(JSON.stringify(config)) } });
    mocks.getApp.mockResolvedValue(withConfig({ name: "Shop", color: "#112233" })); // the icon is gone
    await expect(saveAppDetails(deps, "a1", null, before, { ...before, icon: "cart" }, true)).rejects.toThrow(STALE_APP_TEXT);
    mocks.getApp.mockResolvedValue(withConfig({ name: "Shop", color: "" }));
    await saveAppDetails(deps, "a1", null, { ...before, color: DEFAULT_APP_COLOR }, { ...before, color: "#ff0000" }, true);
    expect(saved().config).toMatchObject({ color: "#ff0000" });
  });

  it("works as before with an agent that answers no base", async () => {
    mocks.getApp.mockResolvedValue({ ...detail, base: undefined });
    mocks.rename.mockResolvedValue("");
    await saveAppDetails(deps, "a1", "", before, { ...before, name: "Store", color: "#ff0000" }, true);
    expect(mocks.rename).toHaveBeenCalledWith("a1", "Store", "");
    expect(mocks.saveApp.mock.calls[0][0]).not.toHaveProperty("base");
  });

  it("renames first, then saves only what changed", async () => {
    await saveAppDetails(deps, "a1", "b0", before, { ...before, name: "Store", icon: "cart" }, true);
    expect(mocks.rename.mock.invocationCallOrder[0]).toBeLessThan(mocks.saveApp.mock.invocationCallOrder[0]);
    // The stored description is kept as it was read, never as the form had it.
    expect(saved().config).toMatchObject({ icon: "cart", description: "Old", color: "#112233" });
  });

  it("sends everything else in the app as stored: secrets as the keep placeholder, ingress and git source intact", async () => {
    const full: AppDetailPayload = {
      base: "b0",
      app: {
        app_id: "a1",
        config: btoa(
          JSON.stringify({
            name: "Shop",
            description: "Old",
            icon: "store",
            color: "#112233",
            files: [
              { filename: "compose.yml", is_encrypted: false },
              { filename: "key.pem", is_encrypted: true },
            ],
            variables: [
              { name: "PLAIN", is_encrypted: false },
              { name: "TOKEN", is_encrypted: true },
            ],
            ingress: {
              domains: [{ domain: "shop.example.com", upstream_port: 8080, ssl: true }],
              redirects: [{ domain: "www.example.com", to: "https://shop.example.com", code: 301, ssl: true }],
            },
            source: {
              repo_url: "https://git.example.com/shop.git",
              branch: "main",
              compose_path: "deploy/compose.yml",
              auto_update: true,
              poll_seconds: 300,
              token_set: true,
            },
          }),
        ),
        files: [
          { name: "compose.yml", content: btoa("services: {}\n") },
          { name: "key.pem", content: btoa("masked"), encrypted: true },
        ],
        variables: [
          { name: "PLAIN", content: btoa("one") },
          { name: "TOKEN", content: btoa("masked"), encrypted: true },
        ],
      },
      revision: 3,
      available_revisions: null,
    };
    mocks.getApp.mockResolvedValue(full);

    await saveAppDetails(deps, "a1", "b0", before, { ...before, icon: "cart", color: "#ff0000", description: "New" }, true);

    expect(mocks.getPublicKey).not.toHaveBeenCalled();
    const body = mocks.saveApp.mock.calls[0][0] as {
      app: Record<string, unknown>;
      config: Record<string, unknown>;
      files: { name: string; encrypted: boolean; content: string }[];
      variables: { name: string; encrypted: boolean; content: string }[];
      source: Record<string, unknown>;
    };
    expect(body.app).toMatchObject({ id: "a1", name: "Shop", icon: "cart", color: "#ff0000" });
    expect(body.config).toMatchObject({ icon: "cart", color: "#ff0000", description: "New" });
    expect(body.files).toEqual([
      { name: "compose.yml", encrypted: false, content: "services: {}\n" },
      { name: "key.pem", encrypted: true, content: ENCRYPTED },
    ]);
    expect(body.variables).toEqual([
      { name: "PLAIN", encrypted: false, content: "one" },
      { name: "TOKEN", encrypted: true, content: ENCRYPTED },
    ]);
    expect(body.config.ingress).toEqual({
      domains: [{ domain: "shop.example.com", upstream_port: 8080, ssl: true }],
      redirects: [{ domain: "www.example.com", to: "https://shop.example.com", code: 301, ssl: true }],
    });
    expect(body.source).toEqual({
      repo_url: "https://git.example.com/shop.git",
      branch: "main",
      compose_path: "deploy/compose.yml",
      auto_update: true,
      poll_seconds: 300,
      token: ENCRYPTED,
    });
    expect(body.config.source).toMatchObject({ token_set: true });
  });
});
