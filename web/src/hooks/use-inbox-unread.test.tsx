import { act, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  NotificationsContext,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import { InboxUnreadProvider } from "@/context/inbox-unread-context";
import { ProfileContext, type ProfileContextValue } from "@/context/profile-context-base";
import { useInboxUnread } from "@/hooks/use-inbox-unread";
import { fakeAPI } from "@/test/fake-api";
import { connectInstance } from "@/test/instance";

function Probe() {
  return <span data-testid="count">{useInboxUnread().count}</span>;
}

function Second() {
  return <span data-testid="count2">{useInboxUnread().count}</span>;
}

function profileOf(userId: string | null) {
  return {
    profile: userId ? { user_id: userId, name: "Ann", email: "", must_change_password: false } : null,
    loading: false,
    refresh: async () => {},
  } as ProfileContextValue;
}

function renderProbe(userId: string | null = "u1", up = true) {
  const handlers = new Set<NotificationHandler>();
  const subscribe = (h: NotificationHandler) => {
    handlers.add(h);
    return () => handlers.delete(h);
  };
  const waitFor = vi.fn();
  let connected = up;
  let user = userId;
  const tree = (id: string | null) => (
    <NotificationsContext.Provider value={{ connected, subscribe, waitFor } as unknown as NotificationsContextValue}>
      <ProfileContext.Provider value={profileOf(id)}>
        <InboxUnreadProvider>
          <Probe />
          {/* A second consumer, like the Inbox page beside the sidebar. */}
          <Second />
        </InboxUnreadProvider>
      </ProfileContext.Provider>
    </NotificationsContext.Provider>
  );
  const { rerender } = render(tree(userId));
  return {
    emit: (n: Notification) => act(() => handlers.forEach((h) => h(n))),
    switchUser: (id: string | null) => {
      user = id;
      rerender(tree(id));
    },
    setConnected: (up: boolean) => {
      connected = up;
      rerender(tree(user));
    },
  };
}

function setVisibility(state: "visible" | "hidden") {
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
  document.dispatchEvent(new Event("visibilitychange"));
}

const page = (active: number) => ({ events: [], next_cursor: "", active });
const count = () => screen.getByTestId("count");

describe("useInboxUnread", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("counts the active Inbox items the API reports", async () => {
    const api = fakeAPI({ "/api/v1/alerts/get-events": page(3) });
    renderProbe();
    await waitFor(() => expect(count()).toHaveTextContent("3"));
    // One event is enough: only the count is wanted.
    expect(new URLSearchParams(api.calls[0].query).get("limit")).toBe("1");
  });

  it("counts on a connected server, which has no profile", async () => {
    connectInstance();
    fakeAPI({ "/api/v1/alerts/get-events": page(3) });
    renderProbe(null);
    await waitFor(() => expect(count()).toHaveTextContent("3"));
  });

  it("serves every consumer from one read, also when an alert fires", async () => {
    let active = 1;
    const api = fakeAPI({ "/api/v1/alerts/get-events": () => page(active) });
    const { emit } = renderProbe();
    await waitFor(() => expect(count()).toHaveTextContent("1"));
    expect(screen.getByTestId("count2")).toHaveTextContent("1");
    expect(api.calls).toHaveLength(1);
    active = 2;
    emit({ type: "alert", ref: "" });
    await waitFor(() => expect(screen.getByTestId("count2")).toHaveTextContent("2"));
    expect(api.calls).toHaveLength(2);
  });

  it("reads again on a settings problem or an archive", async () => {
    let active = 0;
    fakeAPI({ "/api/v1/alerts/get-events": () => page(active) });
    const { emit } = renderProbe();
    await waitFor(() => expect(count()).toHaveTextContent("0"));
    // Another API process recorded the problems: only server_settings comes here.
    active = 2;
    emit({ type: "server_settings", ref: "", payload: { server_id: "s1" } });
    await waitFor(() => expect(count()).toHaveTextContent("2"));
    active = 0;
    emit({ type: "inbox", ref: "", payload: { archived: 2, restored: 0 } });
    await waitFor(() => expect(count()).toHaveTextContent("0"));
  });

  it("reads again when the stream comes back or the page is visible", async () => {
    let active = 0;
    const api = fakeAPI({ "/api/v1/alerts/get-events": () => page(active) });
    const { setConnected } = renderProbe();
    await waitFor(() => expect(api.calls).toHaveLength(1));
    active = 1;
    setConnected(false);
    setConnected(true);
    await waitFor(() => expect(count()).toHaveTextContent("1"));
    expect(api.calls).toHaveLength(2);
    active = 2;
    setVisibility("hidden");
    setVisibility("visible");
    await waitFor(() => expect(count()).toHaveTextContent("2"));
    expect(api.calls).toHaveLength(3);
  });

  it("reads again when the first connection opens after the first read", async () => {
    let active = 0;
    const api = fakeAPI({ "/api/v1/alerts/get-events": () => page(active) });
    const { setConnected } = renderProbe("u1", false);
    await waitFor(() => expect(api.calls).toHaveLength(1));
    // An archive between the read and the stream's first connection.
    active = 4;
    setConnected(true);
    await waitFor(() => expect(count()).toHaveTextContent("4"));
    expect(api.calls).toHaveLength(2);
  });

  it("drops the previous user's count while the next user's loads", async () => {
    let release: () => void = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    let slow = false;
    const fetchMock = fakeAPI({ "/api/v1/alerts/get-events": () => page(1) }).fetchMock;
    const fast = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (url, init) => {
      if (slow) await gate;
      return fast(url, init);
    });
    const { switchUser } = renderProbe("u1");
    await waitFor(() => expect(count()).toHaveTextContent("1"));
    slow = true;
    switchUser("u2");
    expect(count()).toHaveTextContent("0");
    release();
    await waitFor(() => expect(count()).toHaveTextContent("1"));
  });

  it("counts nothing outside the provider", () => {
    render(<Second />);
    expect(screen.getByTestId("count2")).toHaveTextContent("0");
  });

  it("counts nothing and reads nothing without a signed-in user", () => {
    const api = fakeAPI({ "/api/v1/alerts/get-events": page(0) });
    renderProbe(null);
    expect(count()).toHaveTextContent("0");
    expect(api.calls).toHaveLength(0);
  });

  it("keeps quiet when the count can't be read", async () => {
    const api = fakeAPI({ "/api/v1/alerts/get-events": new Error("down") });
    renderProbe();
    await waitFor(() => expect(api.calls).toHaveLength(1));
    expect(count()).toHaveTextContent("0");
  });
});
