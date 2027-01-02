import type { ReactNode } from "react";
import { act, renderHook, waitFor as waitUntil } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { AppsProvider } from "@/context/apps-context";
import { DELETE_APP_TIMEOUT_MS, SaveFailedError } from "@/context/apps-context-base";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { useApps } from "@/context/use-apps";
import { keepRevisions, keptRevisions, resetRevisionsCache, revisionsEpoch } from "@/lib/revisions";
import { readAppDetail } from "@/hooks/use-app-detail";
import { claimCreate, holdCreate, onUnattendedCreate, pendingCreates } from "@/lib/held-creates";
import { DEPLOY_FAILURE_PREFIX, FAILED_ELSEWHERE, FAILURE_TTL_MS } from "@/lib/deploy-failures";

vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true }) }));
let activeServerId = "srv-1";
let disconnectedAt: string | null = null;
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ activeServerId, activeServer: { id: activeServerId, disconnectedAt } }),
}));
const waitFor = vi.fn();
const handlers: ((n: { type: string; ref?: string; payload?: unknown }) => void)[] = [];
vi.mock("@/context/use-notifications", () => ({
  useNotifications: () => ({
    subscribe: (h: (typeof handlers)[number]) => {
      handlers.push(h);
      return () => {
        handlers.splice(handlers.indexOf(h), 1);
      };
    },
    waitFor,
    connected: true,
  }),
}));

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });

// The API refuses a save whose compose file references a storage the server
// doesn't have with a 400 and the reason.
const refusal = "unresolved storage variable: ${WF_STORAGE_NOPE_PATH}: there is no storage \"nope\" on this server";

const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
  const url = String(input);
  if (url.includes("/api/v1/app/get-apps?")) return json(200, { data: { apps: [] } });
  if (url.includes("/api/v1/app/get-apps-status")) {
    return json(200, {
      data: {
        apps: [
          { app_id: "a1", status_code: 1, backups: [{ name: "db", state: "late", last_success: 1 }], containers: [{ container_id: "c1", name: "shop-web-1", status_code: 1, exit_code: 0 }] },
          { app_id: "a2", status_code: 5, backups: null },
        ],
      },
    });
  }
  if (url.includes("/api/v1/app/delete-app")) return json(202, { data: { request_id: "del-1" } });
  if (url.includes("/api/v1/app/refresh-apps")) return json(202, { data: {} });
  if (url.includes("/api/v1/app/save-app")) return json(400, { success: false, message: refusal });
  if (url.includes("/api/v1/app/control-app")) return new Response("bad gateway", { status: 502 });
  return json(500, {});
});

const wrapper = ({ children }: { children: ReactNode }) => <AppsProvider>{children}</AppsProvider>;

describe("AppsProvider commands", () => {
  beforeEach(() => vi.stubGlobal("fetch", fetchMock));
  afterEach(() => vi.unstubAllGlobals());

  it("rejects a refused save with the server's reason, which the editor shows", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await expect(
      result.current.saveApp({ app: { id: "a1" }, config: {}, files: [], variables: [] }),
    ).rejects.toThrow(refusal);
    expect(waitFor).not.toHaveBeenCalled();
  });

  it("falls back to the status when the refusal has no message", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await expect(result.current.control("a1", "start")).rejects.toThrow("Request failed: 502");
  });
});

describe("AppsProvider app list", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    activeServerId = "srv-1";
  });
  const appOn = (serverId: string) => ({ id: `app-of-${serverId}`, server_id: serverId, name: "web", version: "1", icon: "", color: "", created_at: "" });
  const serve = (failing: () => boolean) =>
    vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
      const url = String(input);
      if (!url.includes("/api/v1/app/get-apps?")) return fetchMock(input);
      return failing() ? json(503, {}) : json(200, { data: { apps: [appOn(new URL(url, "http://x").searchParams.get("server_id")!)] } });
    });

  it("keeps the last list when reading it again fails, and says so", async () => {
    let down = false;
    serve(() => down);
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.apps).toHaveLength(1));
    const { apps } = result.current;
    down = true;
    await act(() => result.current.refresh());
    expect(result.current.apps).toBe(apps);
    expect(result.current.error).toBe("Failed to load apps: 503");
    down = false;
    await act(() => result.current.refresh());
    expect(result.current.error).toBeNull();
  });

  it("asks the agent of a disconnected server for nothing", async () => {
    serve(() => false);
    const asked = () => fetchMock.mock.calls.filter(([url]) => String(url).includes("/refresh-apps")).length;
    fetchMock.mockClear();
    disconnectedAt = "2027-01-01T00:00:00Z";
    try {
      const { result } = renderHook(() => useApps(), { wrapper });
      await waitUntil(() => expect(result.current.apps).toHaveLength(1));
      await act(() => result.current.refresh());
      expect(asked()).toBe(0);
    } finally {
      disconnectedAt = null;
    }
  });

  it("doesn't show one server's apps on another whose list can't be read", async () => {
    let down = false;
    serve(() => down);
    const { result, rerender } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.apps).toHaveLength(1));
    down = true;
    activeServerId = "srv-2";
    rerender();
    await waitUntil(() => expect(result.current.error).not.toBeNull());
    expect(result.current.apps).toEqual([]);
  });
});

describe("AppsProvider and the app_list notice", () => {
  const appOf = (id: string) => ({ id, server_id: "srv-1", name: id, version: "1", icon: "", color: "", created_at: "" });
  const notify = (serverId: string) =>
    act(() => {
      for (const h of handlers) h({ type: "app_list", payload: { server_id: serverId } });
    });
  let stored: string[];
  let agent: string[];
  let reads: number;
  beforeEach(() => {
    waitFor.mockReset();
    stored = ["a1"];
    agent = ["a1"];
    reads = 0;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/api/v1/app/refresh-apps")) return json(202, { data: { request_id: "list-9" } });
      if (!url.includes("/api/v1/app/get-apps?")) return fetchMock(input);
      reads++;
      return json(200, { data: { apps: stored.map(appOf) } });
    });
  });
  afterEach(() => vi.unstubAllGlobals());

  it("reads the list again, without a loading state, and only for the open server", async () => {
    const loading: boolean[] = [];
    const { result } = renderHook(
      () => {
        const apps = useApps();
        loading.push(apps.loading);
        return apps;
      },
      { wrapper },
    );
    await waitUntil(() => expect(result.current.apps).toHaveLength(1));
    await waitUntil(() => expect(result.current.loading).toBe(false));
    const before = reads;
    loading.length = 0;
    notify("srv-2");
    expect(reads).toBe(before);
    stored = ["a1", "a2"];
    notify("srv-1");
    await waitUntil(() => expect(result.current.apps.map((a) => a.id)).toEqual(["a1", "a2"]));
    expect(reads).toBe(before + 1);
    expect(loading).not.toContain(true);
  });

  // The agent's answer comes before the API has stored its lists.
  it("reconcile answers an app the agent has and the stored list doesn't yet", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    agent = ["a1", "a2"];
    waitFor.mockResolvedValueOnce({ status: 0, payload: { apps: agent.map(appOf) } });
    let list: { id: string; serverId: string }[] = [];
    await act(async () => {
      list = await result.current.reconcile();
    });
    expect(list.map((a) => [a.id, a.serverId])).toEqual([["a1", "srv-1"], ["a2", "srv-1"]]);
  });
});

describe("AppsProvider backups", () => {
  beforeEach(() => vi.stubGlobal("fetch", fetchMock));
  afterEach(() => {
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  it("keeps each app's containers from the status and its pushes", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() =>
      expect(result.current.containersByApp).toEqual({
        a1: [{ container_id: "c1", name: "shop-web-1", status_code: 1, exit_code: 0 }],
      }),
    );
    const crashed = { container_id: "c2", name: "blog-db-1", status_code: 4, exit_code: 1, error: "out of memory" };
    act(() => {
      for (const h of handlers) {
        h({ type: "apps_status", payload: { server_id: "srv-1", apps: [{ app_id: "a2", status_code: 4, containers: [crashed] }] } });
      }
    });
    await waitUntil(() => expect(result.current.containersByApp).toEqual({ a2: [crashed] }));
  });

  it("keeps each app's backup health from the status and its pushes", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.backupsByApp.a1).toEqual([{ name: "db", state: "late", last_success: 1 }]));
    expect(result.current.statusByApp).toEqual({ a1: 1, a2: 5 });
    expect(result.current.backupsByApp.a2).toBeUndefined();

    act(() => {
      for (const h of handlers) {
        h({ type: "apps_status", payload: { server_id: "srv-1", apps: [{ app_id: "a2", status_code: 1, backups: [{ name: "media", state: "failing" }] }] } });
        h({ type: "apps_status", payload: { server_id: "other", apps: [] } });
      }
    });
    await waitUntil(() => expect(result.current.backupsByApp).toEqual({ a2: [{ name: "media", state: "failing" }] }));
  });

  it("asks to delete the backups with the app and reports whether they were", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockResolvedValueOnce({ status: 0, payload: { warnings: [], volumes_deleted: false, backups_deleted: true } });
    await expect(result.current.remove("a1", { deleteBackups: true })).resolves.toEqual({
      warnings: [],
      volumesDeleted: false,
      backupsDeleted: true,
    });
    // fetch's second argument, which the mock's signature leaves out.
    const del = fetchMock.mock.calls.find(([u]) => String(u).includes("/api/v1/app/delete-app")) as unknown as [string, RequestInit];
    expect(JSON.parse(String(del[1].body))).toEqual({
      app_id: "a1",
      delete_volumes: false,
      delete_backups: true,
      server_id: "srv-1",
    });
  });

  it("waits for a delete longer than the agent can take", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockClear();
    waitFor.mockResolvedValueOnce({ status: 0, payload: {} });
    await result.current.remove("a1");
    // The agent's worst case is about 8 minutes (backups settled in every storage).
    expect(waitFor).toHaveBeenLastCalledWith("del-1", DELETE_APP_TIMEOUT_MS);
    expect(DELETE_APP_TIMEOUT_MS).toBeGreaterThanOrEqual(9 * 60_000);
  });
});

describe("AppsProvider apps", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("knows which apps a template manages", async () => {
    const app = { server_id: "srv-1", name: "shop", version: "1", icon: "", color: "", created_at: "" };
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) =>
        String(input).includes("/api/v1/app/get-apps?")
          ? json(200, { data: { apps: [{ ...app, id: "a1", template_id: "t1" }, { ...app, id: "a2", template_id: "" }] } })
          : json(202, { data: {} }),
      ),
    );
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.apps).toHaveLength(2));
    expect(result.current.apps.map((a) => a.templateId)).toEqual(["t1", undefined]);
  });

  it("drops a deleted app also when the read after the delete fails", async () => {
    const app = { server_id: "srv-1", name: "shop", version: "1", icon: "", color: "", created_at: "" };
    let deleted = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.includes("/api/v1/app/get-apps?"))
          return deleted ? json(500, {}) : json(200, { data: { apps: [{ ...app, id: "a1" }, { ...app, id: "a2" }] } });
        if (url.includes("delete-app")) deleted = true;
        return json(202, { data: { request_id: "r1" } });
      }),
    );
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.apps).toHaveLength(2));
    waitFor.mockResolvedValueOnce({ status: 0, payload: {} });
    await act(() => result.current.remove("a1"));
    expect(result.current.apps.map((a) => a.id)).toEqual(["a2"]);
  });
});

describe("AppsProvider and the kept histories", () => {
  const history = { current: "c", deployed: "b", revisions: [] };
  const accepting = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (/control-app|rollback-app|rename-app|delete-app|save-app/.test(url)) return json(202, { data: { request_id: "r1" } });
    return fetchMock(input);
  });
  beforeEach(() => {
    vi.stubGlobal("fetch", accepting);
    waitFor.mockReset().mockResolvedValue({ status: 0, payload: {} });
    resetRevisionsCache();
    keepRevisions("a1", "3", history, 0);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("forgets an app's history when a control or a roll back succeeds, so a draft that went live is read again", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await act(() => result.current.control("a1", "start"));
    expect(keptRevisions("a1", "3")).toBeNull();
    expect(revisionsEpoch("a1")).toBe(1);
    keepRevisions("a1", "3", history, 1);
    await act(() => result.current.rollback("a1", "abc"));
    expect(keptRevisions("a1", "3")).toBeNull();
    expect(revisionsEpoch("a1")).toBe(2);
  });

  it("keeps it across a stop or a restart, which move nothing; a pull forgets it", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await act(() => result.current.control("a1", "stop"));
    await act(() => result.current.control("a1", "restart"));
    expect(keptRevisions("a1", "3")).toEqual(history);
    expect(revisionsEpoch("a1")).toBe(0);
    await act(() => result.current.control("a1", "update"));
    expect(keptRevisions("a1", "3")).toBeNull();
    expect(revisionsEpoch("a1")).toBe(1);
  });

  it("forgets the app's kept history and shared read after a rename, a roll back or a pull, which may not move its version", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    const getApp = vi.fn(async () => ({ app: { app_id: "a1", config: "", files: [], variables: [] }, revision: 1, available_revisions: null }));
    const commands: [string, () => Promise<unknown>][] = [
      ["rename", () => result.current.rename("a1", "shop2")],
      ["rollback", () => result.current.rollback("a1", "abc")],
      ["update", () => result.current.control("a1", "update")],
    ];
    for (const [name, run] of commands) {
      resetRevisionsCache();
      keepRevisions("a1", "3", history, 0);
      await readAppDetail(getApp, "a1", "3");
      await act(run);
      expect(keptRevisions("a1", "3"), name).toBeNull();
      const calls = getApp.mock.calls.length;
      await readAppDetail(getApp, "a1", "3");
      expect(getApp, name).toHaveBeenCalledTimes(calls + 1);
    }
  });

  it("forgets the shared read after a failed save or rename too: the app may have changed", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    const getApp = vi.fn(async () => ({ app: { app_id: "a1", config: "", files: [], variables: [] }, revision: 1, available_revisions: null }));
    const commands: [string, () => Promise<unknown>][] = [
      ["save", () => result.current.saveApp({ app: { id: "a1" }, config: {}, files: [], variables: [] })],
      ["rename", () => result.current.rename("a1", "shop2")],
    ];
    for (const [name, run] of commands) {
      waitFor.mockResolvedValue({ status: 1, error: "port is already allocated" });
      await readAppDetail(getApp, "a1", "3");
      await act(() => expect(run()).rejects.toThrow());
      const calls = getApp.mock.calls.length;
      await readAppDetail(getApp, "a1", "3");
      expect(getApp, name).toHaveBeenCalledTimes(calls + 1);
    }
  });

  it("sends what a save or a rename was based on, and answers the base after a rename", async () => {
    const bodies: Record<string, unknown>[] = [];
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/save-app|rename-app/.test(String(input))) {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return json(202, { data: { request_id: "r1" } });
      }
      return fetchMock(input);
    });
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    const check = { base: "b1", save_id: "save-0002", after: ["save-0001"] };
    const app = { config: {}, files: [], variables: [] };
    await act(async () => {
      await result.current.saveApp({ ...app, app: { id: "a1" }, ...check });
      await result.current.saveApp({ ...app, app: { name: "web" }, new_app_id: "n1", save_id: "save-0003", after: [] });
      waitFor.mockResolvedValue({ status: 0, payload: { app_id: "a1", name: "Store", base: "b2" } });
      expect(await result.current.rename("a1", "Store", "b1")).toBe("b2");
      waitFor.mockResolvedValue({ status: 0, payload: { app_id: "a1", name: "Store" } });
      expect(await result.current.rename("a1", "Store", "")).toBe("");
    });
    expect(bodies[0]).toMatchObject(check);
    expect(bodies[0]).not.toHaveProperty("new_app_id");
    expect(bodies[1]).toMatchObject({ new_app_id: "n1", save_id: "save-0003", after: [] });
    expect(bodies[1]).not.toHaveProperty("base");
    expect(bodies[2]).toEqual({ app_id: "a1", name: "Store", base: "b1", server_id: "srv-1" });
    expect(bodies[3]).not.toHaveProperty("base");
  });

  it("keeps the shared read across a start, a stop or a restart", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    const getApp = vi.fn(async () => ({ app: { app_id: "a1", config: "", files: [], variables: [] }, revision: 1, available_revisions: null }));
    await readAppDetail(getApp, "a1", "3");
    for (const action of ["start", "stop", "restart"] as const) await act(() => result.current.control("a1", action));
    await readAppDetail(getApp, "a1", "3");
    expect(getApp).toHaveBeenCalledTimes(1);
  });

  it("keeps it when the control fails", async () => {
    vi.stubGlobal("fetch", fetchMock);
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await expect(result.current.control("a1", "start")).rejects.toThrow();
    expect(keptRevisions("a1", "3")).toEqual(history);
    expect(revisionsEpoch("a1")).toBe(0);
  });

  it("drops an app's bookkeeping with the app", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    await act(() => result.current.control("a1", "stop"));
    waitFor.mockResolvedValueOnce({ status: 0, payload: {} });
    await act(() => result.current.remove("a1"));
    expect(keptRevisions("a1", "3")).toBeNull();
    expect(revisionsEpoch("a1")).toBe(0);
  });
});

describe("AppsProvider failed deploys", () => {
  // save-app is accepted (its result comes over SSE), refresh-apps too.
  const accepting = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/api/v1/app/save-app")) return json(202, { data: { request_id: "save-1" } });
    if (url.includes("/api/v1/app/refresh-apps")) return json(202, { data: { request_id: "list-1" } });
    if (url.includes("/api/v1/app/control-app")) return json(202, { data: { request_id: "ctl-1" } });
    return fetchMock(input);
  });
  beforeEach(() => {
    waitFor.mockReset();
    vi.stubGlobal("fetch", accepting);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("rejects a save the agent failed with a SaveFailedError", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockResolvedValueOnce({ status: 1, error: "docker compose up: exit status 1: port is already allocated" });
    const err = await result.current.saveApp({ app: { name: "web" }, config: {}, files: [], variables: [] }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(SaveFailedError);
    expect((err as Error).message).toBe("docker compose up: exit status 1: port is already allocated");
  });

  it("waits a save as long as asked, and re-reads the list when a save that outlived it answers", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockRejectedValueOnce(new WaitTimeoutError());
    await expect(
      result.current.saveApp({ app: { name: "web" }, config: {}, files: [], variables: [] }, { timeoutMs: 300_000 }),
    ).rejects.toBeInstanceOf(WaitTimeoutError);
    expect(waitFor).toHaveBeenCalledWith("save-1", 300_000);
    const reads = () => accepting.mock.calls.filter(([u]) => String(u).includes("/api/v1/app/get-apps?")).length;
    const before = reads();
    act(() => {
      for (const h of handlers) h({ type: "operation_result", ref: "save-1" });
    });
    await waitUntil(() => expect(reads()).toBe(before + 1));
    // Only once: the ref is forgotten after its answer.
    act(() => {
      for (const h of handlers) h({ type: "operation_result", ref: "save-1" });
    });
    expect(reads()).toBe(before + 1);
  });

  it("names the timed-out command's request, and hands its late result to the create it held", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockRejectedValueOnce(new WaitTimeoutError());
    const err: unknown = await result.current
      .saveApp({ app: { name: "web" }, config: {}, files: [], variables: [] })
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(WaitTimeoutError);
    expect((err as WaitTimeoutError).ref).toBe("save-1");
    const c = claimCreate("srv-1", "web", "n1")!;
    holdCreate(c.slot, "save-1");
    const heard = vi.fn();
    const stop = onUnattendedCreate(heard);
    act(() => {
      for (const h of handlers) h({ type: "operation_result", ref: "save-1", status: 1, error: "boom" } as never);
    });
    // Once the list is read again.
    await waitUntil(() => expect(heard).toHaveBeenCalledWith(expect.objectContaining({ name: "web" }), { failed: true, error: "boom" }));
    stop();
    expect(pendingCreates()).toEqual([]);
  });

  it("hands a late success the list read again, its app among it", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockRejectedValueOnce(new WaitTimeoutError());
    await result.current.saveApp({ app: { name: "web" }, config: {}, files: [], variables: [] }).catch(() => {});
    const c = claimCreate("srv-1", "web", "n1")!;
    holdCreate(c.slot, "save-1");
    const heard = vi.fn();
    const stop = onUnattendedCreate(heard);
    act(() => {
      for (const h of handlers) h({ type: "operation_result", ref: "save-1", status: 0 } as never);
    });
    await waitUntil(() => expect(heard).toHaveBeenCalledWith(expect.objectContaining({ name: "web" }), { failed: false, error: "", list: [] }));
    stop();
  });

  it("reconciles: waits for the agent's list, then reads the catalog again", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockResolvedValueOnce({ status: 0 });
    await expect(result.current.reconcile()).resolves.toEqual([]);
    expect(waitFor).toHaveBeenCalledWith("list-1", undefined);
  });

  it("holds a noted failure until a report shows the app running, or a start goes through", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.statusByApp).toEqual({ a1: 1, a2: 5 }));
    act(() => {
      result.current.noteDeployFailure("a2", "boom");
      result.current.noteDeployFailure("a3", "bang");
    });
    expect(result.current.deployFailures).toEqual({ a2: "boom", a3: "bang" });
    // A report that still shows it stopped keeps it.
    act(() => {
      for (const h of handlers) h({ type: "apps_status", payload: { server_id: "srv-1", apps: [{ app_id: "a2", status_code: 2 }] } });
    });
    expect(result.current.deployFailures).toEqual({ a2: "boom", a3: "bang" });
    // A report showing it running ends it.
    act(() => {
      for (const h of handlers) h({ type: "apps_status", payload: { server_id: "srv-1", apps: [{ app_id: "a2", status_code: 1 }] } });
    });
    await waitUntil(() => expect(result.current.deployFailures).toEqual({ a3: "bang" }));
    // A stop leaves it; a start that went through ends it.
    waitFor.mockResolvedValue({ status: 0 });
    await act(() => result.current.control("a3", "stop"));
    expect(result.current.deployFailures).toEqual({ a3: "bang" });
    await act(() => result.current.control("a3", "start"));
    expect(result.current.deployFailures).toEqual({});
  });

  it("holds a failure noted while the last report read the app running, until a new report", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.statusByApp).toEqual({ a1: 1, a2: 5 }));
    // A failed create can leave containers up: a1 reads running already.
    act(() => result.current.noteDeployFailure("a1", "boom"));
    expect(result.current.deployFailures).toEqual({ a1: "boom" });
    // Storage keeps the time only, never the error text.
    expect(JSON.stringify({ ...localStorage })).not.toContain("boom");
    // The next report is the same as the last one: it still counts.
    // One of the same millisecond would not: it may be older than the failure.
    const noted = Date.now();
    await waitUntil(() => expect(Date.now()).toBeGreaterThan(noted));
    act(() => {
      for (const h of handlers)
        h({
          type: "apps_status",
          payload: { server_id: "srv-1", apps: [{ app_id: "a1", status_code: 1 }, { app_id: "a2", status_code: 5 }] },
        });
    });
    await waitUntil(() => expect(result.current.deployFailures).toEqual({}));
  });

  it("lets a remembered failure go once it expires, in a tab that stays open", async () => {
    localStorage.setItem(DEPLOY_FAILURE_PREFIX + "a2", String(Date.now() - FAILURE_TTL_MS + 100));
    const { result } = renderHook(() => useApps(), { wrapper });
    expect(result.current.deployFailures).toEqual({ a2: FAILED_ELSEWHERE });
    await waitUntil(() => expect(result.current.deployFailures).toEqual({}), { timeout: 3000 });
    expect(localStorage.getItem(DEPLOY_FAILURE_PREFIX + "a2")).toBeNull();
  });

  it("ends a noted failure when a save of the app goes through", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    act(() => result.current.noteDeployFailure("a9", "boom"));
    waitFor.mockResolvedValue({ status: 0 });
    await act(async () => {
      await result.current.saveApp({ draft: true, app: { id: "a9" }, config: {}, files: [], variables: [] });
    });
    // A draft deploys nothing.
    expect(result.current.deployFailures).toEqual({ a9: "boom" });
    await act(async () => {
      await result.current.saveApp({ app: { id: "a9" }, config: {}, files: [], variables: [] });
    });
    expect(result.current.deployFailures).toEqual({});
  });

  it("forgets the app's kept history and shared read after every save, draft or deploy", async () => {
    const { result } = renderHook(() => useApps(), { wrapper });
    await waitUntil(() => expect(result.current.loading).toBe(false));
    waitFor.mockResolvedValue({ status: 0 });
    const history = { current: "c", deployed: "b", revisions: [] };
    const getApp = vi.fn(async () => ({ app: { app_id: "a9", config: "", files: [], variables: [] }, revision: 1, available_revisions: null }));
    for (const draft of [true, false]) {
      resetRevisionsCache();
      keepRevisions("a9", "3", history, 0);
      await readAppDetail(getApp, "a9", "3");
      await act(async () => {
        await result.current.saveApp({ draft, app: { id: "a9" }, config: {}, files: [], variables: [] });
      });
      expect(keptRevisions("a9", "3")).toBeNull();
      const calls = getApp.mock.calls.length;
      await readAppDetail(getApp, "a9", "3");
      expect(getApp).toHaveBeenCalledTimes(calls + 1);
    }
  });
});
