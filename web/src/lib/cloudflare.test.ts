import { act, renderHook, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  NotificationsContext,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import {
  CLOUDFLARE_FAST_MS,
  CLOUDFLARE_SLOW_MS,
  checkHostname,
  connectAccount,
  disconnectAccount,
  publicationInfo,
  publishHostname,
  refreshDomains,
  releaseHostname,
  replaceRecords,
  retryTunnel,
  useCloudflareConnection,
  usePublications,
  type PublicationState,
} from "@/lib/cloudflare";
import { connection, dnsRecord, publication, publications } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";

const CONNECTION = "/api/v1/cloudflare/get-connection";
const PUBLICATIONS = "/api/v1/cloudflare/get-publications";

let handlers: NotificationHandler[] = [];
const subscribe = (h: NotificationHandler) => {
  handlers.push(h);
  return () => (handlers = handlers.filter((x) => x !== h));
};
const ctx = (connected: boolean) =>
  ({ connected, subscribe, waitFor: () => new Promise(() => {}) }) as unknown as NotificationsContextValue;
let value = ctx(true);
const wrapper = ({ children }: { children: ReactNode }) => createElement(NotificationsContext.Provider, { value }, children);
const emit = (n: Partial<Notification>) => act(async () => handlers.forEach((h) => h({ type: "cloudflare", ref: "", ...n })));
const pass = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

let hidden = false;
const setHidden = (next: boolean) =>
  act(async () => {
    hidden = next;
    document.dispatchEvent(new Event("visibilitychange"));
  });

beforeEach(() => {
  handlers = [];
  value = ctx(true);
  hidden = false;
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (hidden ? "hidden" : "visible") });
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("Cloudflare calls", () => {
  it("send what the API takes", async () => {
    const api = fakeAPI({
      "/api/v1/cloudflare/connect": {},
      "/api/v1/cloudflare/refresh-domains": null,
      "/api/v1/cloudflare/disconnect": { left: ["tunnel winterflow-0123456789abcdef"] },
      "/api/v1/cloudflare/replace-records": null,
      "/api/v1/cloudflare/publish-hostname": null,
      "/api/v1/cloudflare/release-hostname": null,
      "/api/v1/cloudflare/retry": null,
      "/api/v1/cloudflare/check-hostname": { usable: false, reason: "In use." },
    });
    expect(await connectAccount("made-up-token")).toEqual([]);
    await connectAccount("made-up-token", "acc-2");
    await refreshDomains();
    expect(await disconnectAccount()).toEqual(["tunnel winterflow-0123456789abcdef"]);
    await disconnectAccount(true);
    const records = [dnsRecord()];
    await replaceRecords("s1", "blog.example.com", records);
    await publishHostname("s1", "a1", "blog.example.com");
    await releaseHostname("blog.example.com");
    await retryTunnel("s1");
    expect(api.posted("/api/v1/cloudflare/connect")).toEqual([
      { token: "made-up-token" },
      { token: "made-up-token", account_id: "acc-2" },
    ]);
    expect(api.posted("/api/v1/cloudflare/disconnect")).toEqual([{}, { force: true }]);
    expect(api.posted("/api/v1/cloudflare/replace-records")).toEqual([{ server_id: "s1", hostname: "blog.example.com", records }]);
    expect(api.posted("/api/v1/cloudflare/publish-hostname")).toEqual([
      { server_id: "s1", app_id: "a1", hostname: "blog.example.com" },
    ]);
    expect(api.posted("/api/v1/cloudflare/release-hostname")).toEqual([{ hostname: "blog.example.com" }]);
    expect(api.posted("/api/v1/cloudflare/retry")).toEqual([{ server_id: "s1" }]);
    expect(await checkHostname("s1", "blog.example.com", "a1")).toEqual({ usable: false, reason: "In use." });
    expect(api.calls.at(-1)?.query).toBe("?server_id=s1&hostname=blog.example.com&app_id=a1");
    // The token is only ever in the body.
    expect(api.calls.every((c) => !c.query.includes("made-up-token") && !c.path.includes("made-up-token"))).toBe(true);
  });
});

describe("publicationInfo", () => {
  it.each<[PublicationState, string, string]>([
    ["publishing", "Publishing", "warn"],
    ["connecting", "Connecting", "warn"],
    ["live", "Live", "ok"],
    ["conflict", "Needs your OK", "warn"],
    ["unclaimed", "Not published", "idle"],
    ["removing", "Removing", "idle"],
    ["disconnected", "Cloudflare not connected", "idle"],
    ["offline", "Server is offline", "bad"],
    ["error", "Error", "bad"],
  ])("%s reads %s", (status, label, tone) => {
    expect(publicationInfo(status)).toMatchObject({ label, tone });
  });

  it("a status it does not know reads Unknown", () => {
    expect(publicationInfo("something-new" as PublicationState)).toMatchObject({ label: "Unknown", tone: "idle" });
  });
});

describe("useCloudflareConnection", () => {
  const reads = (api: ReturnType<typeof fakeAPI>) => api.calls.filter((c) => c.path === CONNECTION).length;

  it("reads the connection, and again on a cloudflare event of any server", async () => {
    let answer = connection({ account_name: "First" });
    const api = fakeAPI({ [CONNECTION]: () => answer });
    const { result } = renderHook(() => useCloudflareConnection(), { wrapper });
    expect(result.current.connection).toBeNull();
    await waitFor(() => expect(result.current.connection?.account_name).toBe("First"));
    answer = connection({ account_name: "Second" });
    await emit({ type: "server_settings", payload: { server_id: "s1" } });
    expect(reads(api)).toBe(1);
    await emit({ payload: { server_id: "s9" } });
    await waitFor(() => expect(result.current.connection?.account_name).toBe("Second"));
    expect(reads(api)).toBe(2);
  });

  it("keeps the last answer when a read fails, and says so", async () => {
    let fail = false;
    fakeAPI({ [CONNECTION]: () => (fail ? new Error("database is busy") : connection()) });
    const { result } = renderHook(() => useCloudflareConnection(), { wrapper });
    await waitFor(() => expect(result.current.connection).not.toBeNull());
    fail = true;
    await act(() => result.current.reload());
    expect(result.current.error).toBe("database is busy");
    expect(result.current.connection?.account_name).toBe("Example Account");
    fail = false;
    await act(() => result.current.reload());
    expect(result.current.error).toBe("");
  });

  it("reads again when the event stream is back after a drop", async () => {
    const api = fakeAPI({ [CONNECTION]: connection() });
    const { result, rerender } = renderHook(() => useCloudflareConnection(), { wrapper });
    await waitFor(() => expect(result.current.connection).not.toBeNull());
    value = ctx(false);
    rerender();
    expect(reads(api)).toBe(1);
    value = ctx(true);
    rerender();
    await waitFor(() => expect(reads(api)).toBe(2));
  });

  it.each<PublicationState>(["publishing", "connecting", "removing"])("reads every 5 s while an address is %s", async (status) => {
    vi.useFakeTimers();
    let answer = connection({ publications: [publication(), publication({ hostname: "shop.example.org", status })] });
    const api = fakeAPI({ [CONNECTION]: () => answer });
    renderHook(() => useCloudflareConnection(), { wrapper });
    await pass(0);
    expect(reads(api)).toBe(1);
    await pass(CLOUDFLARE_FAST_MS);
    expect(reads(api)).toBe(2);
    answer = connection();
    await pass(CLOUDFLARE_FAST_MS);
    expect(reads(api)).toBe(3);
    // All live: only the slow read is left.
    await pass(CLOUDFLARE_SLOW_MS - 1);
    expect(reads(api)).toBe(3);
    await pass(1);
    expect(reads(api)).toBe(4);
  });

  it("reads every 5 s while disconnecting", async () => {
    vi.useFakeTimers();
    const api = fakeAPI({ [CONNECTION]: connection({ state: "disconnecting", publications: [] }) });
    renderHook(() => useCloudflareConnection(), { wrapper });
    await pass(0);
    await pass(CLOUDFLARE_FAST_MS);
    expect(reads(api)).toBe(2);
  });

  it("reads nothing while hidden, and at once when shown again", async () => {
    vi.useFakeTimers();
    const api = fakeAPI({ [CONNECTION]: connection({ publications: [publication({ status: "publishing" })] }) });
    renderHook(() => useCloudflareConnection(), { wrapper });
    await pass(0);
    await setHidden(true);
    await pass(10 * CLOUDFLARE_SLOW_MS);
    expect(reads(api)).toBe(1);
    await setHidden(false);
    await pass(0);
    expect(reads(api)).toBe(2);
    await pass(CLOUDFLARE_FAST_MS);
    expect(reads(api)).toBe(3);
  });

  it("a hidden tab leaves events and a returning stream until it is shown", async () => {
    const api = fakeAPI({ [CONNECTION]: connection() });
    const { result, rerender } = renderHook(() => useCloudflareConnection(), { wrapper });
    await waitFor(() => expect(result.current.connection).not.toBeNull());
    await setHidden(true);
    await emit({ payload: { server_id: "s1" } });
    value = ctx(false);
    rerender();
    value = ctx(true);
    rerender();
    await act(async () => {});
    expect(reads(api)).toBe(1);
    await setHidden(false);
    await waitFor(() => expect(reads(api)).toBe(2));
  });

  it("asks for no OK while disconnecting", async () => {
    fakeAPI({
      [CONNECTION]: connection({ state: "disconnecting", publications: [publication({ status: "conflict", conflict: [dnsRecord()] })] }),
    });
    const { result } = renderHook(() => useCloudflareConnection(), { wrapper });
    await waitFor(() => expect(result.current.connection?.publications[0]).toMatchObject({ status: "disconnected", conflict: [] }));
  });

  it("stops with the page", async () => {
    vi.useFakeTimers();
    const api = fakeAPI({ [CONNECTION]: connection() });
    const { unmount } = renderHook(() => useCloudflareConnection(), { wrapper });
    await pass(0);
    unmount();
    await pass(10 * CLOUDFLARE_SLOW_MS);
    expect(reads(api)).toBe(1);
    expect(handlers).toHaveLength(0);
  });
});

describe("usePublications", () => {
  it("reads a server's addresses, or one app's, with the connection's state", async () => {
    const api = fakeAPI({ [PUBLICATIONS]: publications({ state: "unauthorized" }) });
    const { result } = renderHook(() => usePublications("s1", "a1"), { wrapper });
    await waitFor(() => expect(result.current.answer?.state).toBe("unauthorized"));
    const q = new URLSearchParams(api.calls[0].query);
    expect(q.get("server_id")).toBe("s1");
    expect(q.get("app_id")).toBe("a1");
  });

  it("reads again on its own server's events and on those without a server", async () => {
    const api = fakeAPI({ [PUBLICATIONS]: publications() });
    const { result } = renderHook(() => usePublications("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    expect(new URLSearchParams(api.calls[0].query).has("app_id")).toBe(false);
    await emit({ payload: { server_id: "s2" } });
    expect(api.calls).toHaveLength(1);
    await emit({ payload: { server_id: "s1" } });
    await waitFor(() => expect(api.calls).toHaveLength(2));
    await emit({ payload: { server_id: "" } });
    await waitFor(() => expect(api.calls).toHaveLength(3));
  });

  it("shows nothing of the server shown before", async () => {
    const api = fakeAPI({
      [PUBLICATIONS]: (_: unknown, q: URLSearchParams) =>
        publications({ publications: [publication({ hostname: `${q.get("server_id")}.example.com` })] }),
    });
    const { result, rerender } = renderHook(({ id }) => usePublications(id), { wrapper, initialProps: { id: "s1" } });
    await waitFor(() => expect(result.current.answer?.publications[0].hostname).toBe("s1.example.com"));
    rerender({ id: "s2" });
    expect(result.current.answer).toBeNull();
    await waitFor(() => expect(result.current.answer?.publications[0].hostname).toBe("s2.example.com"));
    rerender({ id: "" });
    expect(result.current.answer).toBeNull();
    expect(api.calls).toHaveLength(2);
  });

  it("keeps the slow read when all are live, since nothing tells of a silent server", async () => {
    vi.useFakeTimers();
    const api = fakeAPI({ [PUBLICATIONS]: publications() });
    renderHook(() => usePublications("s1"), { wrapper });
    await pass(0);
    await pass(CLOUDFLARE_SLOW_MS - 1);
    expect(api.calls).toHaveLength(1);
    await pass(1);
    expect(api.calls).toHaveLength(2);
  });
});
