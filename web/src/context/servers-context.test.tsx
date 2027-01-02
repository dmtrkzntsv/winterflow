import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { NotFound } from "@/components/not-found";
import { DefaultServer, ServerScope } from "@/components/server-routes";
import { ServersProvider } from "@/context/servers-context";
import { useServers } from "@/context/use-servers";

vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true }) }));
vi.mock("@/context/use-notifications", () => ({
  useNotifications: () => ({ subscribe: () => () => {}, connected: true }),
}));

const SERVERS = [
  { id: "s1", organization_id: "o", name: "Alpha", created_at: "", last_seen_at: null },
  { id: "s2", organization_id: "o", name: "Beta", created_at: "", last_seen_at: null },
  { id: "s3", organization_id: "o", name: "Gamma", created_at: "", last_seen_at: null, features: { ingress: true } },
];

beforeEach(() => {
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string) =>
      Promise.resolve(
        new Response(
          JSON.stringify(
            url.includes("get-servers-status")
              ? { data: { servers: [] } }
              : { success: true, data: { servers: SERVERS } },
          ),
        ),
      ),
    ),
  );
});
afterEach(() => vi.unstubAllGlobals());

// Probe shows where the tab is and which server it is scoped to, and offers
// the switcher's action.
function Probe() {
  const { pathname, search } = useLocation();
  const { activeServer, selectServer, statusByServer } = useServers();
  return (
    <div>
      <span data-testid="at">{pathname + search}</span>
      <span data-testid="server">{activeServer?.name ?? "-"}</span>
      <span data-testid="liveness">{JSON.stringify(statusByServer)}</span>
      <span data-testid="left">{activeServer?.disconnectedAt ?? "-"}</span>
      <button onClick={() => selectServer("s2")}>switch</button>
      <button onClick={() => selectServer("s3")}>switch to ingress</button>
      <button onClick={() => selectServer("s4")}>switch to disconnected</button>
      <button onClick={() => selectServer(activeServer?.id ?? "")}>same</button>
    </div>
  );
}

function renderAt(url: string) {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <ServersProvider>
        <Routes>
          <Route path="/" element={<DefaultServer fallback={<Probe />} />} />
          <Route path="/server/:serverId" element={<ServerScope />}>
            <Route index element={<Probe />} />
            <Route path="monitoring" element={<Probe />} />
            <Route path="settings/:section" element={<Probe />} />
            <Route path="new" element={<Probe />} />
            <Route path="app/:appId" element={<Probe />} />
          </Route>
          <Route path="/inbox" element={<Probe />} />
          <Route path="/templates" element={<Probe />} />
          <Route path="/runs" element={<Probe />} />
          <Route path="/inbox-archive" element={<Probe />} />
          <Route path="/settings/members" element={<Probe />} />
          <Route path="/user/tokens" element={<Probe />} />
          <Route path="*" element={<NotFound />} />
        </Routes>
      </ServersProvider>
    </MemoryRouter>,
  );
}

const at = () => screen.getByTestId("at").textContent;
const server = () => screen.getByTestId("server").textContent;

describe("server-scoped URLs", () => {
  it("takes the server from the URL, not the first one", async () => {
    renderAt("/server/s2/app/a9");
    expect(await screen.findByText("Beta")).toBeInTheDocument();
    expect(at()).toBe("/server/s2/app/a9");
  });

  it("opens the default server's dashboard at /", async () => {
    renderAt("/");
    await screen.findByTestId("at");
    expect(at()).toBe("/server/s1");
    expect(server()).toBe("Alpha");
  });

  it("shows an error page for an unknown server id", async () => {
    renderAt("/server/nope/settings/general");
    expect(await screen.findByText("Server not found")).toBeInTheDocument();
    expect(screen.queryByTestId("at")).not.toBeInTheDocument();
  });

  it("shows an error page for unscoped and unknown routes", async () => {
    renderAt("/settings");
    expect(await screen.findByText("Page not found")).toBeInTheDocument();
  });

  it("keeps Domains on a server without ingress: its page turns ingress on", async () => {
    renderAt("/server/s1/settings/domains?x=1");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2/settings/domains");
    expect(server()).toBe("Beta");
  });

  it("opens General when switching from a section that isn't one", async () => {
    renderAt("/server/s1/settings/nope");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2/settings/general");
  });

  it.each(["storages", "docker", "general", "agent"])("keeps the %s section when switching between servers' settings", async (section) => {
    renderAt(`/server/s1/settings/${section}`);
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe(`/server/s2/settings/${section}`);
  });

  it("keeps Domains when the new server has ingress", async () => {
    renderAt("/server/s1/settings/domains");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch to ingress").click());
    expect(at()).toBe("/server/s3/settings/domains");
  });

  it("stays on the organization's settings and only changes the active server", async () => {
    renderAt("/settings/members");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/settings/members");
    expect(server()).toBe("Beta");
  });

  it("lands on the new server's Apps when switching from an app or the new-app page", async () => {
    renderAt("/server/s1/app/a1");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2");
  });

  it("lands on the new server's Apps when switching from the new-app page", async () => {
    renderAt("/server/s1/new?from=git");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2");
  });

  it.each(["/inbox", "/templates", "/runs", "/runs?server=s1&app=a1"])("stays on %s (organization-wide) and only changes the active server", async (url) => {
    renderAt(url);
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe(url);
    expect(server()).toBe("Beta");
  });

  it("does nothing when the picked server is already the active one", async () => {
    renderAt("/server/s1/settings/domains");
    await screen.findByText("Alpha");
    act(() => screen.getByText("same").click());
    expect(at()).toBe("/server/s1/settings/domains");
  });

  it("matches the organization-wide pages at a path segment, not a prefix", async () => {
    renderAt("/inbox-archive");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2");
  });

  it("keeps selectServer's identity across navigation", async () => {
    const seen = new Set<unknown>();
    function Spy() {
      const { selectServer } = useServers();
      seen.add(selectServer);
      return null;
    }
    render(
      <MemoryRouter initialEntries={["/server/s1"]}>
        <ServersProvider>
          <Routes>
            <Route
              path="*"
              element={
                <>
                  <Spy />
                  <Probe />
                </>
              }
            />
          </Routes>
        </ServersProvider>
      </MemoryRouter>,
    );
    await screen.findByText("Alpha");
    const before = seen.size;
    act(() => screen.getByText("switch").click());
    await screen.findByText("Beta");
    expect(seen.size).toBe(before);
  });

  it("scopes monitoring to the URL's server and keeps it when switching", async () => {
    renderAt("/server/s1/monitoring");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch").click());
    expect(at()).toBe("/server/s2/monitoring");
    expect(server()).toBe("Beta");
  });

  it("shows an error page for monitoring of an unknown server", async () => {
    renderAt("/server/nope/monitoring");
    expect(await screen.findByText("Server not found")).toBeInTheDocument();
  });

  it("has no unscoped /monitoring", async () => {
    renderAt("/monitoring");
    expect(await screen.findByText("Page not found")).toBeInTheDocument();
  });

  it("falls back to the first server outside a server's scope", async () => {
    renderAt("/user/tokens");
    expect(await screen.findByText("Alpha")).toBeInTheDocument();
  });
});

describe("a disconnected server", () => {
  const LEFT = "2027-01-01T10:00:00Z";
  beforeEach(() => {
    const list = [...SERVERS, { id: "s4", organization_id: "o", name: "Delta", created_at: "", last_seen_at: LEFT, disconnected_at: LEFT }];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) =>
        Promise.resolve(
          new Response(
            JSON.stringify(
              url.includes("get-servers-status")
                ? { data: { servers: ["s1", "s4"].map((server_id) => ({ server_id, liveness: "online" })) } }
                : { success: true, data: { servers: list } },
            ),
          ),
        ),
      ),
    );
  });

  it("never reads online, whatever was last heard of it", async () => {
    renderAt("/server/s4");
    expect(await screen.findByText("Delta")).toBeInTheDocument();
    expect(screen.getByTestId("left")).toHaveTextContent(LEFT);
    await waitFor(() => expect(JSON.parse(screen.getByTestId("liveness").textContent ?? "{}")).toEqual({ s1: "online", s4: "unknown" }));
  });

  it("opens its Overview when switching from a settings section it doesn't have", async () => {
    renderAt("/server/s1/settings/storages");
    await screen.findByText("Alpha");
    act(() => screen.getByText("switch to disconnected").click());
    expect(at()).toBe("/server/s4/settings/general");
  });
});
