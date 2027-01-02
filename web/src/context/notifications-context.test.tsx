import { act, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { NotificationsProvider } from "@/context/notifications-context";
import { WAIT_TIMEOUT, WaitTimeoutError, type NotificationsContextValue } from "@/context/notifications-context-base";
import { useNotifications } from "@/context/use-notifications";
import { connectInstance } from "@/test/instance";

const recheck = vi.hoisted(() => vi.fn(async () => {}));
vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true, recheck }) }));

type Stream = { readyState?: number; onopen?: () => void; onerror?: () => void; onmessage?: (e: { data: string }) => void };
let streams: Stream[];

beforeEach(() => {
  streams = [];
  vi.stubGlobal(
    "EventSource",
    class {
      onopen?: () => void;
      onerror?: () => void;
      onmessage?: (e: { data: string }) => void;
      constructor() {
        streams.push(this);
      }
      close() {}
    },
  );
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

// mount renders the provider and records every context value it hands out.
function mount() {
  const seen: NotificationsContextValue[] = [];
  function Probe() {
    seen.push(useNotifications());
    return null;
  }
  render(
    <NotificationsProvider>
      <Probe />
    </NotificationsProvider>,
  );
  const send = (n: unknown) => act(() => streams[0].onmessage?.({ data: JSON.stringify(n) }));
  return { seen, latest: () => seen[seen.length - 1], send };
}

describe("NotificationsProvider", () => {
  it("keeps subscribe and waitFor across reconnects; only connected changes", () => {
    const { seen, latest } = mount();
    const first = latest();
    expect(first.connected).toBe(false);
    act(() => streams[0].onopen?.());
    expect(latest().connected).toBe(true);
    act(() => streams[0].onerror?.());
    expect(latest().connected).toBe(false);
    expect(new Set(seen.map((v) => v.subscribe)).size).toBe(1);
    expect(new Set(seen.map((v) => v.waitFor)).size).toBe(1);
    expect(latest()).not.toBe(first);
  });

  // A dropped stream (a network blip, a restart, or the server ending a
  // stream whose session was revoked) is reconnected by the browser's
  // EventSource on its own. That must stay invisible: the same stream object
  // comes back, no new one is opened, a pending waitFor still resolves.
  it("rides out a server-ended stream without a new EventSource or a lost waitFor", async () => {
    const { latest, send } = mount();
    act(() => streams[0].onopen?.());
    const pending = latest().waitFor("r1");
    act(() => streams[0].onerror?.());
    expect(latest().connected).toBe(false);
    act(() => streams[0].onopen?.());
    expect(latest().connected).toBe(true);
    expect(streams).toHaveLength(1);
    send({ type: "app.save", ref: "r1", status: 0 });
    await expect(pending).resolves.toMatchObject({ ref: "r1" });
  });

  it("delivers notifications to subscribers, past a faulty one and a malformed message", () => {
    const { latest, send } = mount();
    const got: string[] = [];
    latest().subscribe(() => {
      throw new Error("faulty");
    });
    const unsubscribe = latest().subscribe((n) => got.push(n.type));
    act(() => streams[0].onmessage?.({ data: "not json" }));
    send({ type: "status", ref: "" });
    unsubscribe();
    send({ type: "later", ref: "" });
    expect(got).toEqual(["status"]);
  });

  it("waitFor resolves with the result, also one that came before it asked", async () => {
    const { latest, send } = mount();
    send({ type: "app.save", ref: "r1", status: 0 });
    await expect(latest().waitFor("r1")).resolves.toMatchObject({ ref: "r1" });
    const pending = latest().waitFor("r2");
    send({ type: "other", ref: "r3" });
    send({ type: "app.save", ref: "r2", status: 1, error: "boom" });
    await expect(pending).resolves.toMatchObject({ ref: "r2", error: "boom" });
  });

  it("waitFor rejects with a WaitTimeoutError when no result comes in time", async () => {
    vi.useFakeTimers();
    const { latest } = mount();
    const pending = latest().waitFor("r9", 1000);
    vi.advanceTimersByTime(1000);
    await expect(pending).rejects.toThrow(WAIT_TIMEOUT);
    await expect(pending).rejects.toBeInstanceOf(WaitTimeoutError);
  });

  // A browser's EventSource gives up for good when a reconnect is answered
  // with an HTTP error, such as a busy connected server's 503.
  describe("when the browser gave the stream up", () => {
    const drop = (i: number, readyState: number) =>
      act(() => {
        streams[i].readyState = readyState;
        streams[i].onerror?.();
      });
    beforeEach(() => {
      vi.useFakeTimers();
      recheck.mockClear();
    });

    it("opens it again on a connected server, later each time, and checks the session", async () => {
      connectInstance();
      const { latest } = mount();
      act(() => streams[0].onopen?.());
      drop(0, 2);
      expect(latest().connected).toBe(false);
      expect(recheck).toHaveBeenCalledTimes(1);
      expect(streams).toHaveLength(1);
      await act(() => vi.advanceTimersByTimeAsync(1_000));
      expect(streams).toHaveLength(2);
      drop(1, 2);
      await act(() => vi.advanceTimersByTimeAsync(1_000));
      expect(streams).toHaveLength(2);
      await act(() => vi.advanceTimersByTimeAsync(1_000));
      expect(streams).toHaveLength(3);
      act(() => streams[2].onopen?.());
      expect(latest().connected).toBe(true);
    });

    it("leaves a stream the browser is reconnecting alone", async () => {
      connectInstance();
      mount();
      drop(0, 0);
      await act(() => vi.advanceTimersByTimeAsync(60_000));
      expect(streams).toHaveLength(1);
      expect(recheck).not.toHaveBeenCalled();
    });

    it("does nothing new elsewhere", async () => {
      mount();
      drop(0, 2);
      await act(() => vi.advanceTimersByTimeAsync(60_000));
      expect(streams).toHaveLength(1);
      expect(recheck).not.toHaveBeenCalled();
    });
  });
});
