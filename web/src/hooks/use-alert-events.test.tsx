import type { ReactNode } from "react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { NotificationsContext, type NotificationsContextValue } from "@/context/notifications-context-base";
import { useAlertEvents, type EventKindFilter } from "@/hooks/use-alert-events";
import type { AlertEvent } from "@/lib/alerts";
import { fakeAPI } from "@/test/fake-api";
import { fakeNotifications } from "@/test/notifications";
import { flushPending } from "@/test/flush";

afterEach(() => vi.unstubAllGlobals());

const event = (id: string, over: Partial<AlertEvent> = {}): AlertEvent => ({
  id,
  rule_id: "r1",
  server_id: "s1",
  app_id: "",
  server_name: "prod-1",
  app_name: "",
  target_kind: "server",
  metric: "cpu",
  kind: "fired",
  value: 93,
  threshold: 90,
  title: `title ${id}`,
  message: "",
  deliveries: [],
  created_at: "2026-10-11T12:00:00Z",
  ...over,
});

type Props = { kind: EventKindFilter; server: string | null };

describe("useAlertEvents", () => {
  it("reads the newest page with the filters and pages on", async () => {
    const api = fakeAPI({
      "/api/v1/alerts/get-events": (_body: unknown, q: URLSearchParams) =>
        q.get("cursor") ? { events: [event("e3")], next_cursor: "" } : { events: [event("e1"), event("e2")], next_cursor: "c2" },
    });
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null },
    });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1", "e2"]));
    expect(result.current.loading).toBe(false);
    expect(result.current.hasMore).toBe(true);
    expect(api.calls[0].query).toBe("");

    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1", "e2", "e3"]));
    expect(api.calls.at(-1)?.query).toBe("?cursor=c2");
    expect(result.current.hasMore).toBe(false);

    rerender({ kind: "fired", server: "s2" });
    await waitFor(() => expect(api.calls.at(-1)?.query).toBe("?kind=fired&server_id=s2"));
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1", "e2"]));
  });

  it("says why the history could not be read", async () => {
    fakeAPI({ "/api/v1/alerts/get-events": new Error("database is locked") });
    const { result } = renderHook(() => useAlertEvents("all", null));
    await waitFor(() => expect(result.current.error).toBe("database is locked"));
    expect(result.current.loading).toBe(false);
    expect(result.current.events).toEqual([]);
  });

  it("clears the previous filter's events at once, and keeps them cleared when the new first page fails", async () => {
    let fail = false;
    fakeAPI({
      "/api/v1/alerts/get-events": () => {
        if (fail) return new Error("boom");
        return { events: [event("e1")], next_cursor: "c1" };
      },
    });
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null },
    });
    await waitFor(() => expect(result.current.events).toHaveLength(1));
    expect(result.current.hasMore).toBe(true);

    fail = true;
    rerender({ kind: "fired", server: null });
    await waitFor(() => expect(result.current.error).toBe("boom"));
    expect(result.current.events).toEqual([]);
    expect(result.current.hasMore).toBe(false);
    expect(result.current.loading).toBe(false);
  });

  it("ignores a response to an outdated filter", async () => {
    const pending: { query: string; resolve: (page: unknown) => void }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (url: string) =>
          new Promise<Response>((resolve) => {
            pending.push({
              query: new URL(url, "http://x").search,
              resolve: (page) => resolve(new Response(JSON.stringify({ success: true, message: "ok", data: page }))),
            });
          }),
      ),
    );
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null },
    });
    await waitFor(() => expect(pending).toHaveLength(1));
    rerender({ kind: "fired", server: null });
    rerender({ kind: "resolved", server: null });
    await waitFor(() => expect(pending).toHaveLength(3));
    expect(pending[1].query).toBe("?kind=fired");
    expect(pending[2].query).toBe("?kind=resolved");

    pending[2].resolve({ events: [event("newer", { kind: "resolved" })], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["newer"]));
    pending[1].resolve({ events: [event("stale")], next_cursor: "" });
    pending[0].resolve({ events: [event("oldest")], next_cursor: "" });
    await flushPending();
    expect(result.current.events.map((e) => e.id)).toEqual(["newer"]);
    expect(result.current.loading).toBe(false);
  });

  it("puts a new event on top when an alert fires, keeping the loaded pages", async () => {
    let first = [event("e1")];
    const api = fakeAPI({
      "/api/v1/alerts/get-events": (_body: unknown, q: URLSearchParams) =>
        q.get("cursor") ? { events: [event("old")], next_cursor: "" } : { events: first, next_cursor: "c1" },
    });
    const sse = fakeNotifications();
    const { result } = renderHook(() => useAlertEvents("all", null), { wrapper: sse.Provider });
    const ids = () => result.current.events.map((e) => e.id);
    await waitFor(() => expect(ids()).toEqual(["e1"]));
    act(() => result.current.loadMore());
    await waitFor(() => expect(ids()).toEqual(["e1", "old"]));

    first = [event("e2"), event("e1")];
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(ids()).toEqual(["e2", "e1", "old"]));
    // The cursor of the loaded pages is untouched: nothing more to load.
    expect(result.current.hasMore).toBe(false);

    // Another notification type reads nothing; a repeated alert adds nothing.
    const reads = api.calls.length;
    act(() => sse.emit({ type: "apps_status", ref: "", payload: {} }));
    await flushPending();
    expect(api.calls).toHaveLength(reads);
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(api.calls).toHaveLength(reads + 1));
    await flushPending();
    expect(ids()).toEqual(["e2", "e1", "old"]);
  });

  it("drops a live update made for an older filter", async () => {
    const pending: { query: string; resolve: (page: unknown) => void }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (url: string) =>
          new Promise<Response>((resolve) => {
            pending.push({
              query: new URL(url, "http://x").search,
              resolve: (page) => resolve(new Response(JSON.stringify({ success: true, message: "ok", data: page }))),
            });
          }),
      ),
    );
    const sse = fakeNotifications();
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null },
      wrapper: sse.Provider,
    });
    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0].resolve({ events: [event("e1")], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1"]));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} })); // live read for "all"
    await waitFor(() => expect(pending).toHaveLength(2));
    rerender({ kind: "resolved", server: null });
    await waitFor(() => expect(pending).toHaveLength(3));
    pending[2].resolve({ events: [event("r1", { kind: "resolved" })], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["r1"]));
    pending[1].resolve({ events: [event("f9")], next_cursor: "" });
    await flushPending();
    expect(result.current.events.map((e) => e.id)).toEqual(["r1"]);
  });

  // pendingFetch answers each read when the test says so.
  function pendingFetch() {
    const pending: { query: string; resolve: (page: unknown) => void; fail: (m: string) => void }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (url: string) =>
          new Promise<Response>((resolve) => {
            pending.push({
              query: new URL(url, "http://x").search,
              resolve: (page) => resolve(new Response(JSON.stringify({ success: true, message: "ok", data: page }))),
              fail: (m) => resolve(new Response(JSON.stringify({ success: false, message: m }), { status: 500 })),
            });
          }),
      ),
    );
    return pending;
  }

  it.each([
    ["kind", { kind: "resolved", server: null } as Props, "?kind=resolved"],
    ["server", { kind: "all", server: "s2" } as Props, "?server_id=s2"],
  ])("drops a queued live read of the old filter when the %s filter changes", async (_name, next, nextQuery) => {
    const pending = pendingFetch();
    const sse = fakeNotifications();
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null },
      wrapper: sse.Provider,
    });
    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0].resolve({ events: [event("e1")], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1"]));
    // One live read in flight, one more queued behind it.
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(pending).toHaveLength(2));
    rerender(next);
    await waitFor(() => expect(pending).toHaveLength(3));
    expect(pending[2].query).toBe(nextQuery);
    pending[1].resolve({ events: [event("old1")], next_cursor: "" });
    await flushPending();
    // Answer any read of the old filter that still went out.
    for (const p of pending.slice(3)) p.resolve({ events: [event("old2")], next_cursor: "old-cursor" });
    await flushPending();
    pending[2].fail("database is locked");
    await waitFor(() => expect(result.current.error).toBe("database is locked"));
    expect(pending.slice(3).map((p) => p.query)).toEqual([]);
    expect(result.current.events).toEqual([]);
    expect(result.current.hasMore).toBe(false);
  });

  it("keeps an event a live update added while the first page was still loading", async () => {
    const pending = pendingFetch();
    const sse = fakeNotifications();
    const { result } = renderHook(() => useAlertEvents("all", null), { wrapper: sse.Provider });
    await waitFor(() => expect(pending).toHaveLength(1));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(pending).toHaveLength(2));
    // The live read is answered first (it saw the new event), then the older first page.
    pending[1].resolve({ events: [event("new"), event("e1")], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["new", "e1"]));
    pending[0].resolve({ events: [event("e1"), event("e0")], next_cursor: "c1" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["new", "e1", "e0"]));
    expect(result.current.hasMore).toBe(true);
    expect(result.current.loading).toBe(false);
  });

  it("clears a stale error once a live update reads fine", async () => {
    const pending = pendingFetch();
    const sse = fakeNotifications();
    const { result } = renderHook(() => useAlertEvents("all", null), { wrapper: sse.Provider });
    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0].fail("database is locked");
    await waitFor(() => expect(result.current.error).toBe("database is locked"));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(pending).toHaveLength(2));
    pending[1].resolve({ events: [event("e1")], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1"]));
    expect(result.current.error).toBeNull();
  });

  it("keeps the cursor of a live read that lands after a failed first page, so the history can still be paged", async () => {
    const pending = pendingFetch();
    const sse = fakeNotifications();
    const { result } = renderHook(() => useAlertEvents("all", null), { wrapper: sse.Provider });
    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0].fail("database is locked");
    await waitFor(() => expect(result.current.error).toBe("database is locked"));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(pending).toHaveLength(2));
    pending[1].resolve({ events: [event("e2"), event("e1")], next_cursor: "c1" });
    await waitFor(() => expect(result.current.hasMore).toBe(true));
    act(() => result.current.loadMore());
    await waitFor(() => expect(pending).toHaveLength(3));
    expect(pending[2].query).toBe("?cursor=c1");
    pending[2].resolve({ events: [event("e0")], next_cursor: "" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e2", "e1", "e0"]));
    expect(result.current.hasMore).toBe(false);

    // A later live read leaves the loaded pages' cursor alone.
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await waitFor(() => expect(pending).toHaveLength(4));
    pending[3].resolve({ events: [event("e3"), event("e2")], next_cursor: "c9" });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e3", "e2", "e1", "e0"]));
    expect(result.current.hasMore).toBe(false);
  });

  it("shows no events for new filters from the very first render, not the old list for a frame", async () => {
    fakeAPI({ "/api/v1/alerts/get-events": { events: [event("e1")], next_cursor: "c1" } });
    const renders: { kind: EventKindFilter; ids: string[]; loading: boolean; hasMore: boolean }[] = [];
    const { result, rerender } = renderHook(
      ({ kind, server }: Props) => {
        const state = useAlertEvents(kind, server);
        renders.push({ kind, ids: state.events.map((e) => e.id), loading: state.loading, hasMore: state.hasMore });
        return state;
      },
      { initialProps: { kind: "all", server: null } },
    );
    await waitFor(() => expect(result.current.events).toHaveLength(1));
    rerender({ kind: "fired", server: null });
    const first = renders.find((r) => r.kind === "fired");
    expect(first).toEqual({ kind: "fired", ids: [], loading: true, hasMore: false });
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1"]));
  });
  it("lists the archived events, and reloads the loaded list in place when the Inbox changes", async () => {
    let active = [event("e1"), event("e2")];
    const api = fakeAPI({
      "/api/v1/alerts/get-events": (_body: unknown, q: URLSearchParams) =>
        q.get("archived") === "true" ? { events: [event("a1")], next_cursor: "" } : { events: active, next_cursor: "" },
    });
    const sse = fakeNotifications();
    const { result, rerender } = renderHook(({ archived }: { archived: boolean }) => useAlertEvents("all", null, archived), {
      wrapper: sse.Provider,
      initialProps: { archived: false },
    });
    const ids = () => result.current.events.map((e) => e.id);
    await waitFor(() => expect(ids()).toEqual(["e1", "e2"]));

    // Removed at once, then someone else's archive drops e2 too.
    act(() => result.current.remove(["e1"]));
    expect(ids()).toEqual(["e2"]);
    active = [event("e1")];
    act(() => sse.emit({ type: "inbox", ref: "", payload: {} }));
    await waitFor(() => expect(ids()).toEqual(["e1"]));
    expect(api.calls.at(-1)?.query).toBe("?limit=50");

    rerender({ archived: true });
    await waitFor(() => expect(ids()).toEqual(["a1"]));
    expect(api.calls.at(-1)?.query).toBe("?archived=true");
  });
  it("reads the loaded list again when the page becomes visible", async () => {
    let active = [event("e1"), event("e2")];
    const api = fakeAPI({ "/api/v1/alerts/get-events": () => ({ events: active, next_cursor: "" }) });
    const { result } = renderHook(() => useAlertEvents("all", null));
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1", "e2"]));
    active = [event("e2")];
    act(() => document.dispatchEvent(new Event("visibilitychange")));
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e2"]));
    expect(api.calls.at(-1)?.query).toBe("?limit=50");
  });
  it("never drops a first page for a reload that fails", async () => {
    let calls = 0;
    let releaseFirst: () => void = () => {};
    const firstLanded = new Promise<void>((r) => (releaseFirst = r));
    const reply = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        calls++;
        if (calls === 1) {
          await firstLanded;
          return reply({ success: true, message: "ok", data: { events: [event("e1")], next_cursor: "" } });
        }
        return reply({ success: false, message: "boom" }, 400);
      }),
    );
    const { result } = renderHook(() => useAlertEvents("all", null));
    // The page becomes visible while the first page is still on its way.
    act(() => document.dispatchEvent(new Event("visibilitychange")));
    await waitFor(() => expect(calls).toBe(2));
    releaseFirst();
    await waitFor(() => expect(result.current.events.map((e) => e.id)).toEqual(["e1"]));
    expect(result.current.loading).toBe(false);
  });

  it("reads every loaded page again when more than a reload's cap is loaded", async () => {
    const at = (i: number) => new Date(Date.UTC(2026, 9, 11, 12, 0, 0) - i * 60_000).toISOString();
    const all = Array.from({ length: 260 }, (_, i) => event(`e${String(i).padStart(3, "0")}`, { created_at: at(i) }));
    let list = all;
    const api = fakeAPI({
      "/api/v1/alerts/get-events": (_b: unknown, q: URLSearchParams) => {
        const cursor = q.get("cursor");
        const from = cursor ? Number(cursor) : 0;
        const n = Number(q.get("limit") ?? "50");
        const page = list.slice(from, from + n);
        return { events: page, next_cursor: from + n < list.length ? String(from + n) : "" };
      },
    });
    const sse = fakeNotifications();
    const { result } = renderHook(() => useAlertEvents("all", null), { wrapper: sse.Provider });
    await waitFor(() => expect(result.current.events).toHaveLength(50));
    for (let i = 1; i <= 4; i++) {
      act(() => result.current.loadMore());
      await waitFor(() => expect(result.current.events).toHaveLength(Math.min(260, 50 * (i + 1))));
    }
    expect(result.current.events).toHaveLength(250);
    // e000 and a loaded event past the first 200 (e220) are archived
    // elsewhere.
    list = all.filter((e) => e.id !== "e000" && e.id !== "e220");
    act(() => sse.emit({ type: "inbox", ref: "", payload: {} }));
    await waitFor(() => expect(result.current.events[0].id).toBe("e001"));
    expect(api.calls.slice(-2).map((c) => c.query)).toEqual(["?limit=200", "?cursor=200&limit=50"]);
    const ids = result.current.events.map((e) => e.id);
    expect(ids).toHaveLength(250);
    expect(ids).not.toContain("e220");
    expect(new Set(ids).size).toBe(250);
    // Load more goes on from the reloaded tail, without duplicates.
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.events).toHaveLength(258));
    expect(new Set(result.current.events.map((e) => e.id)).size).toBe(258);
  });

  it("does not carry a reload in flight over to the next filter", async () => {
    const pending = pendingFetch();
    const sse = fakeNotifications();
    const { result, rerender } = renderHook(({ kind, server }: Props) => useAlertEvents(kind, server), {
      initialProps: { kind: "all", server: null } as Props,
      wrapper: sse.Provider,
    });
    await waitFor(() => expect(pending).toHaveLength(1));
    pending[0].resolve({ events: [event("e1")], next_cursor: "" });
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => sse.emit({ type: "inbox", ref: "", payload: {} })); // a reload for "all"
    await waitFor(() => expect(pending).toHaveLength(2));
    rerender({ kind: "resolved", server: null });
    await waitFor(() => expect(pending).toHaveLength(3));
    pending[2].resolve({ events: [], next_cursor: "c1" });
    // The new filter's list is loaded although the old reload still runs,
    // and Load more is not held up by it.
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => result.current.loadMore());
    await waitFor(() => expect(pending).toHaveLength(4));
    expect(pending[3].query).toContain("cursor=c1");
    pending[1].resolve({ events: [event("x")], next_cursor: "" });
  });

  it("reads again whenever the stream connects, the first time too", async () => {
    let page = [event("e1")];
    const api = fakeAPI({ "/api/v1/alerts/get-events": () => ({ events: page, next_cursor: "" }) });
    let connected = false;
    const wrapper = ({ children }: { children: ReactNode }) => (
      <NotificationsContext.Provider
        value={{ connected, subscribe: () => () => {}, waitFor: () => new Promise(() => {}) } as unknown as NotificationsContextValue}
      >
        {children}
      </NotificationsContext.Provider>
    );
    const { result, rerender } = renderHook(() => useAlertEvents("all", null), { wrapper });
    const ids = () => result.current.events.map((e) => e.id);
    await waitFor(() => expect(ids()).toEqual(["e1"]));
    // Archived by another member before the stream first opened.
    page = [];
    connected = true;
    rerender();
    await waitFor(() => expect(ids()).toEqual([]));
    page = [event("e2")];
    connected = false;
    rerender();
    connected = true;
    rerender();
    await waitFor(() => expect(ids()).toEqual(["e2"]));
    expect(api.calls).toHaveLength(3);
  });
});
