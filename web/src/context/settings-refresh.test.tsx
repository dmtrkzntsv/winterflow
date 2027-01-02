import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { InboxUnreadProvider } from "@/context/inbox-unread-context";
import {
  NotificationsContext,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import { ProfileContext, type ProfileContextValue } from "@/context/profile-context-base";
import { ServersProvider } from "@/context/servers-context";
import { useServers } from "@/context/use-servers";
import { useAlertEvents } from "@/hooks/use-alert-events";
import { useActiveAlerts } from "@/hooks/use-alerts";
import { useInboxUnread } from "@/hooks/use-inbox-unread";

vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true }) }));

const problem = {
  rule_id: "", target_kind: "server", metric: "settings.ingress", server_id: "s1", app_id: "",
  server_name: "homelab", app_name: "", value: 0, threshold: 0, severity: "error",
  title: "Ingress isn't running.", message: "Ingress isn't running.",
};

// What the API answers now; the test changes it as another API process
// would, then sends only server_settings.
let api: { ingress: boolean; left?: string; events: unknown[]; active: unknown[] };
let calls: string[] = [];
// hold keeps every answer back until release.
let hold: Promise<void> | null = null;
let release: () => void = () => {};

function answer(path: string): unknown {
  if (path.endsWith("/get-servers")) {
    return { success: true, data: { servers: [{ id: "s1", organization_id: "o", name: "homelab", created_at: "", last_seen_at: null, disconnected_at: api.left, features: { ingress: api.ingress } }] } };
  }
  if (path.endsWith("/get-servers-status")) return { data: { servers: [] } };
  if (path.endsWith("/get-events")) return { data: { events: api.events, next_cursor: "", active: api.events.length } };
  if (path.endsWith("/get-active")) return { data: api.active };
  return { data: null };
}

function Probe() {
  const { servers } = useServers();
  const { events } = useAlertEvents("all", null);
  const { data: active } = useActiveAlerts();
  const { count } = useInboxUnread();
  return (
    <div>
      <span data-testid="left">{servers[0]?.disconnectedAt ?? "-"}</span>
      <span data-testid="ingress">{String(!!servers[0]?.features?.ingress)}</span>
      <span data-testid="events">{events.length}</span>
      <span data-testid="active">{active.length}</span>
      <span data-testid="unread">{count}</span>
    </div>
  );
}

function renderShell() {
  const handlers = new Set<NotificationHandler>();
  const notifications = {
    connected: true,
    subscribe: (h: NotificationHandler) => {
      handlers.add(h);
      return () => handlers.delete(h);
    },
    waitFor: vi.fn(),
  } as unknown as NotificationsContextValue;
  const profile = { profile: { user_id: "u1", name: "Ann", email: "", must_change_password: false }, loading: false, refresh: async () => {} } as ProfileContextValue;
  const tree = (connected: boolean) => (
    <MemoryRouter>
      <NotificationsContext.Provider value={{ ...notifications, connected }}>
        <ProfileContext.Provider value={profile}>
          <ServersProvider>
            <InboxUnreadProvider>
              <Probe />
            </InboxUnreadProvider>
          </ServersProvider>
        </ProfileContext.Provider>
      </NotificationsContext.Provider>
    </MemoryRouter>
  );
  const { rerender } = render(tree(true));
  const emit = (n: Notification) => act(() => handlers.forEach((h) => h(n)));
  return Object.assign(emit, { stream: (up: boolean) => rerender(tree(up)) });
}

const shown = (id: string) => screen.getByTestId(id).textContent;
const count = (suffix: string) => calls.filter((c) => c.endsWith(suffix)).length;

describe("a server_settings event", () => {
  beforeEach(() => {
    localStorage.clear();
    api = { ingress: false, events: [], active: [] };
    calls = [];
    hold = null;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        const path = new URL(url, "http://x").pathname;
        calls.push(path);
        if (hold) await hold;
        return new Response(JSON.stringify(answer(path)));
      }),
    );
  });
  afterEach(() => vi.unstubAllGlobals());

  it("server_settings alone updates the Inbox, the sidebar count and the servers", async () => {
    const emit = renderShell();
    await waitFor(() => expect(count("/get-servers")).toBe(1));
    await waitFor(() => expect(count("/get-active")).toBe(1));
    expect(shown("ingress")).toBe("false");

    api = {
      ingress: true,
      events: [{ ...problem, id: "p1", kind: "fired", deliveries: [], created_at: new Date().toISOString() }],
      active: [{ ...problem, since: new Date().toISOString(), problem_id: "ingress.running" }],
    };
    emit({ type: "server_settings", ref: "", payload: { server_id: "s1" } });
    await waitFor(() => expect(shown("events")).toBe("1"));
    await waitFor(() => expect(shown("active")).toBe("1"));
    await waitFor(() => expect(shown("unread")).toBe("1"));
    await waitFor(() => expect(shown("ingress")).toBe("true"));
  });

  it("makes one more read of each after a burst, not one per event", async () => {
    const emit = renderShell();
    await waitFor(() => expect(count("/get-servers")).toBe(1));
    await waitFor(() => expect(count("/get-active")).toBe(1));
    await waitFor(() => expect(count("/get-events")).toBe(2));
    const before = { servers: count("/get-servers"), events: count("/get-events"), active: count("/get-active") };

    hold = new Promise<void>((r) => (release = r));
    // Three alert notices, then the server_settings that follows them.
    emit({ type: "alert", ref: "", payload: { kind: "fired" } });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    emit({ type: "alert", ref: "", payload: { kind: "fired" } });
    emit({ type: "alert", ref: "", payload: { kind: "fired" } });
    emit({ type: "server_settings", ref: "", payload: { server_id: "s1" } });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    api = { ...api, ingress: true };
    hold = null;
    release();
    await waitFor(() => expect(shown("ingress")).toBe("true"));
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20));
    });
    // Each reader: the read under way and one more after it, at most.
    expect(count("/get-servers") - before.servers).toBeLessThanOrEqual(2);
    // Two readers of the history: the Inbox's list and the unread count.
    expect(count("/get-events") - before.events).toBeLessThanOrEqual(4);
    expect(count("/get-active") - before.active).toBeLessThanOrEqual(2);
  });

  // The notice of a disconnect goes only to the browsers of the API process
  // that handled it; a page on another one finds out by reading again.
  it.each([
    ["the page becomes visible", () => act(() => void document.dispatchEvent(new Event("visibilitychange")))],
    ["the stream comes back", (shell: ReturnType<typeof renderShell>) => {
      shell.stream(false);
      shell.stream(true);
    }],
    ["the server goes quiet", (shell: ReturnType<typeof renderShell>) =>
      shell({ type: "server_status", ref: "", payload: { server_id: "s1", liveness: "unknown" } })],
  ])("shows a server disconnected elsewhere once %s", async (_, happen) => {
    const shell = renderShell();
    await waitFor(() => expect(count("/get-servers")).toBe(1));
    api = { ...api, left: "2027-01-01T00:00:00Z" };
    happen(shell);
    await waitFor(() => expect(shown("left")).toBe("2027-01-01T00:00:00Z"));
    expect(count("/get-servers")).toBe(2);
  });
});
