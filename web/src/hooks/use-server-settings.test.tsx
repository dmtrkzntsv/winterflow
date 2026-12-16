import type { ReactNode } from "react";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { NotificationsContext, type NotificationHandler, type NotificationsContextValue } from "@/context/notifications-context-base";
import { useServerSettings } from "@/hooks/use-server-settings";
import { fakeAPI } from "@/test/fake-api";

let handlers: NotificationHandler[] = [];
let connected = true;

// subscribe keeps its identity across renders, as the provider's does.
const subscribe = (h: NotificationHandler) => {
  handlers.push(h);
  return () => {
    handlers = handlers.filter((x) => x !== h);
  };
};
const waitForResult = vi.fn();

function wrapper({ children }: { children: ReactNode }) {
  const value = { connected, subscribe, waitFor: waitForResult } as unknown as NotificationsContextValue;
  return <NotificationsContext.Provider value={value}>{children}</NotificationsContext.Provider>;
}

let version = 0;
let api: ReturnType<typeof fakeAPI>;
const reads = () => api.calls.filter((c) => c.path === "/api/v1/server/get-settings").length;

function setVisibility(state: "visible" | "hidden") {
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
  document.dispatchEvent(new Event("visibilitychange"));
}

describe("useServerSettings", () => {
  beforeEach(() => {
    handlers = [];
    connected = true;
    version = 0;
    api = fakeAPI({
      "/api/v1/server/get-settings": () => ({
        settings: { exec: { per_app: 5 }, backups: { retention_days: 180 + version } },
        problems: [],
        bases: { backups: `b${version}` },
        ingress: null,
        monitoring: null,
        updated_at: "2026-12-15T09:00:00Z",
      }),
    });
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    setVisibility("visible");
  });

  it("reads again on a server_settings event for its server only", async () => {
    const { result } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer?.settings.backups?.retention_days).toBe(180));
    version = 1;
    act(() => handlers.forEach((h) => h({ type: "server_settings", ref: "", payload: { server_id: "s2" } })));
    act(() => handlers.forEach((h) => h({ type: "command_run", ref: "", payload: { server_id: "s1" } })));
    expect(reads()).toBe(1);
    act(() => handlers.forEach((h) => h({ type: "server_settings", ref: "", payload: { server_id: "s1" } })));
    await waitFor(() => expect(result.current.answer?.settings.backups?.retention_days).toBe(181));
    expect(result.current.answer?.bases).toEqual({ backups: "b1" });
  });

  it("reads a stale page again when visible", async () => {
    const { result } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    setVisibility("hidden");
    expect(reads()).toBe(1);
    version = 2;
    setVisibility("visible");
    await waitFor(() => expect(result.current.answer?.settings.backups?.retention_days).toBe(182));
    expect(reads()).toBe(2);
  });

  it("reads again when the event stream reconnects", async () => {
    const { result, rerender } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    connected = false;
    rerender();
    version = 3;
    connected = true;
    rerender();
    await waitFor(() => expect(result.current.answer?.settings.backups?.retention_days).toBe(183));
    expect(reads()).toBe(2);
  });

  it("reads once when the page opens before the stream is up", async () => {
    connected = false;
    const { result, rerender } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    connected = true;
    rerender();
    await act(async () => {
      await Promise.resolve();
    });
    expect(reads()).toBe(1);
  });

  it("ignores a save's answer for a server it no longer shows", async () => {
    const { result, rerender } = renderHook(({ id }) => useServerSettings(id), { wrapper, initialProps: { id: "s1" } });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    const stale = result.current.accept;
    version = 4;
    rerender({ id: "s2" });
    act(() => stale({ settings: { exec: {} as never, backups: { retention_days: 30 } }, bases: {} }));
    await waitFor(() => expect(result.current.answer?.settings.backups?.retention_days).toBe(184));
    expect(api.calls.at(-1)?.query).toBe("?server_id=s2");
  });

  it("reads nothing without a server", async () => {
    const { result } = renderHook(() => useServerSettings(""), { wrapper });
    await act(async () => {
      await Promise.resolve();
    });
    expect(reads()).toBe(0);
    expect(result.current.answer).toBeNull();
  });

  it("shows a save's answer and drops a read begun before it", async () => {
    let release: (() => void) | null = null;
    const { result } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.answer).not.toBeNull());
    // A slow read of the old values is under way when the save answers.
    api.fetchMock.mockImplementationOnce(async () => {
      await new Promise<void>((r) => (release = r));
      return new Response(JSON.stringify({ success: true, data: { settings: { exec: {}, backups: { retention_days: 1 } }, problems: [], bases: {}, ingress: null, monitoring: null, updated_at: null } }));
    });
    let reading: Promise<void> = Promise.resolve();
    act(() => {
      reading = result.current.reload();
    });
    act(() => result.current.accept({ settings: { exec: {} as never, backups: { retention_days: 30 } }, bases: { backups: "saved" } }));
    expect(result.current.answer?.settings.backups?.retention_days).toBe(30);
    await act(async () => {
      release?.();
      await reading;
    });
    expect(result.current.answer?.settings.backups?.retention_days).toBe(30);
    expect(result.current.answer?.bases).toEqual({ backups: "saved" });
  });

  it("says why a read failed", async () => {
    api = fakeAPI({ "/api/v1/server/get-settings": new Error("not allowed") });
    const { result } = renderHook(() => useServerSettings("s1"), { wrapper });
    await waitFor(() => expect(result.current.error).toBe("not allowed"));
    expect(result.current.answer).toBeNull();
  });
});
