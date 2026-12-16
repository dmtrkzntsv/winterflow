import type { ReactNode } from "react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { HISTORY_POLL_MS, useRunHistory } from "@/components/runs/use-run-history";
import {
  NotificationsContext,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import type { HistoryRun } from "@/lib/app-commands";
import { fakeAPI } from "@/test/fake-api";

let handlers: NotificationHandler[] = [];
// subscribe and waitFor are stable, as the provider's are.
const subscribe = (h: NotificationHandler) => {
  handlers.push(h);
  return () => (handlers = handlers.filter((x) => x !== h));
};
const waitFor_ = () => new Promise(() => {});
const ctx = (connected: boolean) => ({ connected, subscribe, waitFor: waitFor_ }) as unknown as NotificationsContextValue;
let value = ctx(true);
const wrapper = ({ children }: { children: ReactNode }) => <NotificationsContext.Provider value={value}>{children}</NotificationsContext.Provider>;
const emit = (n: Notification) => act(() => handlers.forEach((h) => h(n)));

const hrun = (id: string, over: Partial<HistoryRun> = {}): HistoryRun => ({
  server_id: "s1",
  run_id: id,
  app_id: "a1",
  service: "app",
  command: "",
  argv: ["ls"],
  status: "exited",
  exit_code: 0,
  started_at: "2026-12-15T10:00:00Z",
  ended_at: "2026-12-15T10:00:01Z",
  timeout_seconds: 300,
  output_bytes: 0,
  truncated: false,
  output_lost: false,
  started_by: "ui:ana@example.com",
  ...over,
});

// pages answers get-history by (live, cursor).
let pages: Record<string, { runs: HistoryRun[]; next_cursor: string }>;
let api: ReturnType<typeof fakeAPI>;
const reads = () => api.calls.filter((c) => c.path === "/api/v1/app/exec/get-history");

let hidden = false;

describe("useRunHistory", () => {
  beforeEach(() => {
    handlers = [];
    value = ctx(true);
    hidden = false;
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (hidden ? "hidden" : "visible") });
    Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
    pages = {};
    api = fakeAPI({
      "/api/v1/app/exec/get-history": (_: unknown, q: URLSearchParams) =>
        pages[`${q.get("live")}:${q.get("cursor") ?? ""}`] ?? { runs: [], next_cursor: "" },
    });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("reads every live page into one list", async () => {
    pages["true:"] = { runs: [hrun("l1", { status: "running" })], next_cursor: "c1" };
    pages["true:c1"] = { runs: [hrun("l2", { status: "running" })], next_cursor: "c2" };
    pages["true:c2"] = { runs: [hrun("l3", { status: "running" })], next_cursor: "" };
    const { result } = renderHook(() => useRunHistory({ serverId: "s1", appId: "a1", live: true, allPages: true }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["l1", "l2", "l3"]));
    expect(result.current.more).toBeNull();
    const q = new URLSearchParams(reads()[0].query);
    expect(q.get("server_id")).toBe("s1");
    expect(q.get("app_id")).toBe("a1");
    expect(q.get("live")).toBe("true");
  });

  it("stops at a cursor that doesn't move", async () => {
    pages["true:"] = { runs: [hrun("l1")], next_cursor: "c1" };
    pages["true:c1"] = { runs: [hrun("l2")], next_cursor: "c1" };
    const { result } = renderHook(() => useRunHistory({ live: true, allPages: true }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["l1", "l2"]));
    expect(reads()).toHaveLength(2);
  });

  it("loads more ended runs, and a reload keeps the pages loaded", async () => {
    pages["false:"] = { runs: [hrun("e3"), hrun("e2")], next_cursor: "c1" };
    pages["false:c1"] = { runs: [hrun("e1")], next_cursor: "" };
    const { result } = renderHook(() => useRunHistory({ live: false, limit: 2 }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e3", "e2"]));
    expect(new URLSearchParams(reads()[0].query).get("limit")).toBe("2");
    act(() => result.current.more?.());
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e3", "e2", "e1"]));
    expect(result.current.more).toBeNull();
    // A new run ended: the pages loaded are read again from the start.
    pages["false:"] = { runs: [hrun("e4"), hrun("e3")], next_cursor: "c9" };
    pages["false:c9"] = { runs: [hrun("e2"), hrun("e1")], next_cursor: "" };
    act(() => result.current.reload());
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e4", "e3", "e2", "e1"]));
    expect(result.current.more).toBeNull();
  });

  it("finds on reload a run that ended among the pages loaded, and drops one that went away", async () => {
    pages["false:"] = { runs: [hrun("e5"), hrun("e4")], next_cursor: "c1" };
    pages["false:c1"] = { runs: [hrun("e3"), hrun("e2")], next_cursor: "c2" };
    pages["false:c2"] = { runs: [hrun("e1")], next_cursor: "" };
    const { result } = renderHook(() => useRunHistory({ live: false, limit: 2 }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e5", "e4"]));
    act(() => result.current.more?.());
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e5", "e4", "e3", "e2"]));

    // L started long ago and just ended: it sorts onto the second page,
    // past page 1 and before the cursor. e4's app was deleted.
    pages["false:"] = { runs: [hrun("e5"), hrun("e3")], next_cursor: "d1" };
    pages["false:d1"] = { runs: [hrun("L"), hrun("e2")], next_cursor: "d2" };
    pages["false:d2"] = { runs: [hrun("e1")], next_cursor: "" };
    act(() => result.current.reload());
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e5", "e3", "L", "e2"]));
    act(() => result.current.more?.());
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e5", "e3", "L", "e2", "e1"]));
    expect(result.current.more).toBeNull();
  });

  it("loads one page for a more asked twice, also while a reload runs", async () => {
    pages["false:"] = { runs: [hrun("e3")], next_cursor: "c1" };
    pages["false:c1"] = { runs: [hrun("e2")], next_cursor: "c2" };
    pages["false:c2"] = { runs: [hrun("e1")], next_cursor: "" };
    const { result } = renderHook(() => useRunHistory({ live: false, limit: 1 }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e3"]));
    act(() => {
      result.current.reload();
      result.current.more?.();
      result.current.more?.();
    });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e3", "e2"]));
    await new Promise((r) => setTimeout(r, 20));
    expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e3", "e2"]);
    expect(reads().filter((c) => new URLSearchParams(c.query).get("cursor") === "c2")).toHaveLength(0);
  });

  it("reads again on a command_run event in scope", async () => {
    const { result } = renderHook(() => useRunHistory({ serverId: "s1", appId: "a1", live: false }), { wrapper });
    await waitFor(() => expect(result.current.runs).toEqual([]));
    expect(reads()).toHaveLength(1);
    pages["false:"] = { runs: [hrun("e1")], next_cursor: "" };
    emit({ type: "command_run", ref: "", payload: { server_id: "s2", app_id: "a1" } });
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "a2" } });
    emit({ type: "apps_status", ref: "", payload: { server_id: "s1" } });
    expect(reads()).toHaveLength(1);
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "a1" } });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e1"]));
    // "" after a catch-up: any app of the server.
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "" } });
    await waitFor(() => expect(reads()).toHaveLength(3));
  });

  it("reads once more after a burst of events, not once per event", async () => {
    let answer!: () => void;
    const { result } = renderHook(() => useRunHistory({ serverId: "s1", live: false }), { wrapper });
    await waitFor(() => expect(result.current.runs).toEqual([]));
    api.fetchMock.mockImplementationOnce(
      (url: string) =>
        new Promise((r) => {
          api.calls.push({ path: new URL(url, "http://x").pathname, query: "", body: undefined });
          answer = () => r(new Response(JSON.stringify({ success: true, data: { runs: [], next_cursor: "" } })));
        }),
    );
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "a1" } });
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "a1" } });
    emit({ type: "command_run", ref: "", payload: { server_id: "s1", app_id: "a1" } });
    expect(reads()).toHaveLength(2);
    await act(async () => answer());
    await waitFor(() => expect(reads()).toHaveLength(3));
    await new Promise((r) => setTimeout(r, 20));
    expect(reads()).toHaveLength(3);
  });

  it("reads every 30 s while the page is visible, and when it becomes visible", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { result } = renderHook(() => useRunHistory({ live: false }), { wrapper });
    await waitFor(() => expect(result.current.runs).toEqual([]));
    expect(HISTORY_POLL_MS).toBe(30_000);
    await act(() => vi.advanceTimersByTimeAsync(HISTORY_POLL_MS));
    await waitFor(() => expect(reads()).toHaveLength(2));
    hidden = true;
    await act(() => vi.advanceTimersByTimeAsync(HISTORY_POLL_MS * 2));
    expect(reads()).toHaveLength(2);
    hidden = false;
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await waitFor(() => expect(reads()).toHaveLength(3));
  });

  it("reads again when the event stream reconnects", async () => {
    const { result, rerender } = renderHook(() => useRunHistory({ live: false }), { wrapper });
    await waitFor(() => expect(result.current.runs).toEqual([]));
    value = ctx(false);
    rerender();
    expect(reads()).toHaveLength(1);
    value = ctx(true);
    rerender();
    await waitFor(() => expect(reads()).toHaveLength(2));
  });

  it("keeps the list and says why when a read fails", async () => {
    pages["false:"] = { runs: [hrun("e1")], next_cursor: "" };
    const { result } = renderHook(() => useRunHistory({ live: false }), { wrapper });
    await waitFor(() => expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e1"]));
    api.fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ success: false, message: "database is down" }), { status: 500 }));
    act(() => result.current.reload());
    await waitFor(() => expect(result.current.error).toBe("database is down"));
    expect(result.current.runs?.map((r) => r.run_id)).toEqual(["e1"]);
  });

  it("reads nothing while disabled", async () => {
    const { result } = renderHook(() => useRunHistory({ live: false, enabled: false }), { wrapper });
    await new Promise((r) => setTimeout(r, 20));
    expect(reads()).toHaveLength(0);
    expect(result.current.runs).toBeNull();
  });
});
