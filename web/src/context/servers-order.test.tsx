import { useState } from "react";
import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { NotificationHandler } from "@/context/notifications-context-base";
import { ServersProvider } from "@/context/servers-context";
import { useServers } from "@/context/use-servers";
import { flushPending } from "@/test/flush";

const auth = vi.hoisted(() => ({ isAuthenticated: true }));
vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: auth.isAuthenticated }) }));
const handlers = new Set<NotificationHandler>();
vi.mock("@/context/use-notifications", () => ({
  useNotifications: () => ({
    subscribe: (h: NotificationHandler) => {
      handlers.add(h);
      return () => handlers.delete(h);
    },
    connected: true,
  }),
}));

// Each read of the server list waits until the test answers it.
let reads: { answer: (ids: string[]) => void; fail: () => void }[] = [];

beforeEach(() => {
  auth.isAuthenticated = true;
  reads = [];
  handlers.clear();
  vi.spyOn(console, "error").mockImplementation(() => {});
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string) => {
      if (url.includes("get-servers-status")) return Promise.resolve(new Response(JSON.stringify({ data: { servers: [] } })));
      return new Promise<Response>((resolve) => {
        reads.push({
          answer: (ids) =>
            resolve(
              new Response(
                JSON.stringify({
                  success: true,
                  data: { servers: ids.map((id) => ({ id, organization_id: "o", name: id, created_at: "", last_seen_at: null })) },
                }),
              ),
            ),
          fail: () => resolve(new Response("{}", { status: 500 })),
        });
      });
    }),
  );
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function Probe() {
  const { servers, loading, error, refresh } = useServers();
  return (
    <div>
      <span data-testid="servers">{servers.map((s) => s.id).join(",")}</span>
      <span data-testid="loading">{String(loading)}</span>
      <span data-testid="error">{error ?? ""}</span>
      <button onClick={() => void refresh()}>refresh</button>
    </div>
  );
}

function renderProbe() {
  render(
    <MemoryRouter>
      <ServersProvider>
        <Probe />
      </ServersProvider>
    </MemoryRouter>,
  );
}

// renderWithLogOut offers "log out", which signs the user out and renders
// the provider again, as the auth context does.
function renderWithLogOut() {
  function Shell() {
    const [, setTick] = useState(0);
    return (
      <MemoryRouter>
        <ServersProvider>
          <Probe />
          <button
            onClick={() => {
              auth.isAuthenticated = false;
              setTick((t) => t + 1);
            }}
          >
            log out
          </button>
        </ServersProvider>
      </MemoryRouter>
    );
  }
  render(<Shell />);
}

const shown = (id: string) => screen.getByTestId(id).textContent;
const settingsChanged = () => act(() => handlers.forEach((h) => h({ type: "server_settings", ref: "", payload: { server_id: "s1" } })));
const settle = () => act(flushPending);

describe("server list reads", () => {
  it("drops a read that ends after logout", async () => {
    renderWithLogOut();
    await waitFor(() => expect(reads).toHaveLength(1));
    act(() => screen.getByText("log out").click());
    await settle();
    expect(shown("servers")).toBe("");
    reads[0].answer(["s1"]);
    await settle();
    expect(shown("servers")).toBe("");
  });

  it("starts no queued read after logout", async () => {
    renderWithLogOut();
    await waitFor(() => expect(reads).toHaveLength(1));
    reads[0].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));

    settingsChanged();
    await waitFor(() => expect(reads).toHaveLength(2));
    settingsChanged(); // waits for the read under way
    act(() => screen.getByText("log out").click());
    reads[1].answer(["s1"]);
    await settle();
    expect(reads).toHaveLength(2);
    expect(shown("servers")).toBe("");
  });

  it("drops a quiet read that started before a full one and ended after it", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    reads[0].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));

    settingsChanged(); // a quiet read, from before the server was added
    await waitFor(() => expect(reads).toHaveLength(2));
    act(() => screen.getByText("refresh").click()); // the server was added
    await waitFor(() => expect(reads).toHaveLength(3));
    reads[2].answer(["s1", "s2"]);
    await waitFor(() => expect(shown("servers")).toBe("s1,s2"));
    reads[1].answer(["s1"]);
    await settle();
    expect(shown("servers")).toBe("s1,s2");
    expect(shown("loading")).toBe("false");
  });

  it("clears loading when a quiet read during the first read answers first", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    settingsChanged();
    await waitFor(() => expect(reads).toHaveLength(2));
    reads[1].answer(["s1", "s2"]);
    await waitFor(() => expect(shown("servers")).toBe("s1,s2"));
    reads[0].answer(["s1"]);
    await settle();
    expect(shown("servers")).toBe("s1,s2");
    expect(shown("loading")).toBe("false");
  });

  it("keeps the first read's list when a quiet read during it fails, in either order", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    settingsChanged();
    await waitFor(() => expect(reads).toHaveLength(2));
    reads[1].fail();
    await settle();
    reads[0].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));
    expect(shown("loading")).toBe("false");
    expect(shown("error")).toBe("");
  });

  it("keeps the first read's list when a quiet read during it fails after it", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    settingsChanged();
    await waitFor(() => expect(reads).toHaveLength(2));
    reads[0].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));
    reads[1].fail();
    await settle();
    expect(shown("servers")).toBe("s1");
    expect(shown("loading")).toBe("false");
    expect(shown("error")).toBe("");
  });

  it("keeps the list it has when reading it again fails", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    reads[0].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));
    act(() => screen.getByText("refresh").click());
    await waitFor(() => expect(reads).toHaveLength(2));
    reads[1].fail();
    await waitFor(() => expect(shown("error")).not.toBe(""));
    expect(shown("servers")).toBe("s1");
    expect(shown("loading")).toBe("false");
  });

  it("shows the first read's failure until a later quiet read brings the list", async () => {
    renderProbe();
    await waitFor(() => expect(reads).toHaveLength(1));
    settingsChanged();
    await waitFor(() => expect(reads).toHaveLength(2));
    reads[0].fail();
    await waitFor(() => expect(shown("error")).not.toBe(""));
    expect(shown("loading")).toBe("false");
    reads[1].answer(["s1"]);
    await waitFor(() => expect(shown("servers")).toBe("s1"));
    expect(shown("error")).toBe("");
  });
});
