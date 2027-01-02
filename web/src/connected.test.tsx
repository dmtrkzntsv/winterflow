import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, Outlet, RouterProvider } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import golden from "../../internal/app/web/testdata/console_routes.golden?raw";
import { RequireAuth } from "@/components/require-auth";
import { AppsProvider } from "@/context/apps-context";
import { AuthProvider } from "@/context/auth-context";
import { NotificationsProvider } from "@/context/notifications-context";
import { ProfileProvider } from "@/context/profile-context";
import { ServersProvider } from "@/context/servers-context";
import { UserProvider } from "@/context/user-context";
import { AppLayout } from "@/layouts/app-layout";
import { resetAuthStateCache } from "@/lib/auth-state";
import { appRoutes } from "@/routes";
import { CONNECTED_STATE } from "@/test/instance";

// The whole UI on a connected server, with only its server faked: every
// request a page makes must be one the server has. The list is the server's
// own (TestConsoleRoutes keeps it).
const ROUTES = new Set(golden.trim().split("\n"));

vi.mock("@/components/code-editor", () => ({ CodeEditor: () => null }));
vi.mock("@/components/metric-chart", async (orig) => ({
  ...(await orig<typeof import("@/components/metric-chart")>()),
  MetricChart: () => null,
}));

const b64 = (o: unknown) => btoa(JSON.stringify(o));
const server = {
  id: "s1",
  organization_id: "o1",
  name: "homelab",
  created_at: "2026-12-01T10:00:00Z",
  last_seen_at: "2026-12-01T10:00:00Z",
  capabilities: [{ name: "version", value: "1.2.3" }],
  features: { ingress: true, tunnel: true, exec: true, exec_env: true, settings: true, settings_server: true, recovery_keys: true },
};
const ANSWERS: Record<string, unknown> = {
  "/api/v1/auth/state": CONNECTED_STATE,
  "/api/v1/console/get-cloud-state": { state: "connected", since: "2026-12-30T10:00:00Z", reason: "" },
  "/api/v1/server/get-servers": { servers: [server] },
  "/api/v1/server/get-servers-status": { servers: [{ server_id: "s1", liveness: "online" }] },
  "/api/v1/app/get-apps": { apps: [
    { id: "a1", server_id: "s1", name: "Shop", version: "3" },
    { id: "a2", server_id: "s1", name: "Blog", version: "3", template_id: "t1" },
    { id: "a3", server_id: "s1", name: "Wiki", version: "3", domains: [{ domain: "wiki.example.com", ssl: true, kind: "route", via: "cloudflare" }] },
  ] },
  "/api/v1/org/list-shared-variables": {
    variables: [{ id: "v1", name: "SMTP_PASS", scope: "org", is_secret: true, value: "<encrypted>", description: "", missing_on: [] }],
    servers: [],
  },
};

let calls: string[] = [];
let underWay = 0;

// quiet waits until no request is under way and the page, given several
// turns to go on with the last answers, has made no other one.
const quiet = () =>
  act(async () => {
    for (let turns = 0, seen = -1; turns < 5; turns++) {
      if (underWay > 0 || calls.length !== seen) turns = 0;
      seen = calls.length;
      await new Promise((r) => setTimeout(r, 0));
    }
  });

beforeEach(() => {
  calls = [];
  underWay = 0;
  resetAuthStateCache();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url, "http://x").pathname;
      calls.push((init?.method ?? "GET") + " " + path);
      underWay++;
      await new Promise((r) => setTimeout(r, 0));
      underWay--;
      const known = path in ANSWERS;
      const data = path === "/api/v1/app/get-app" ? { app: { app_id: "a", config: b64({ name: "x", files: [], variables: [] }), files: [], variables: [] } } : ANSWERS[path];
      return new Response(JSON.stringify({ success: known, message: "not here", data: data ?? null }), { status: known ? 200 : 404 });
    }),
  );
  vi.stubGlobal(
    "EventSource",
    class {
      static CLOSED = 2;
      readyState = 1;
      constructor(url: string) {
        calls.push("GET " + new URL(url, "http://x").pathname);
      }
      addEventListener() {}
      removeEventListener() {}
      close() {}
    },
  );
});
afterEach(() => {
  resetAuthStateCache();
  vi.unstubAllGlobals();
});

it.each([
  ["/server/s1", "Shop"],
  ["/server/s1/new", "Compose file"],
  ["/server/s1/new?from=compose", "New app from a compose file"],
  ["/server/s1/app/a1", "Shop"],
  ["/server/s1/app/a1?tab=configuration", "Shop"],
  ["/server/s1/app/a1?tab=metrics", "Shop"],
  ["/server/s1/app/a1?tab=commands", "Shop"],
  ["/server/s1/app/a1?tab=backups", "Shop"],
  ["/server/s1/app/a2?tab=settings", "Blog"],
  ["/server/s1/app/a3", "Wiki"],
  ["/server/s1/app/a3?tab=configuration", "Wiki"],
  ["/server/s1/monitoring", "Monitoring"],
  ["/runs", "Runs"],
  ["/server/s1/settings/general", "Overview"],
  ["/server/s1/settings/agent", "Agent"],
  ["/server/s1/settings/domains", "Domains"],
  ["/server/s1/settings/storages", "Storage"],
  ["/server/s1/settings/docker", "Docker"],
  ["/server/s1/settings/recovery-keys", "Recovery keys"],
  ["/settings/variables", "Shared variables"],
  ["/settings/members", "Members"],
  ["/inbox", "Inbox"],
])("%s asks only for what a connected server has", async (url, heading) => {
  const router = createMemoryRouter(
    [
      {
        element: (
          <ServersProvider>
            <AppsProvider>
              <Outlet />
            </AppsProvider>
          </ServersProvider>
        ),
        children: [
          {
            element: (
              <RequireAuth>
                <AppLayout />
              </RequireAuth>
            ),
            children: appRoutes,
          },
          { path: "/login", element: <p>signed out</p> },
        ],
      },
    ],
    { initialEntries: [url] },
  );
  render(
    <AuthProvider>
      <UserProvider>
        <ProfileProvider>
          <NotificationsProvider>
            <RouterProvider router={router} />
          </NotificationsProvider>
        </ProfileProvider>
      </UserProvider>
    </AuthProvider>,
  );
  expect((await screen.findAllByText(heading)).length).toBeGreaterThan(0);
  await waitFor(() => expect(calls).toContain("GET /api/v1/app/get-apps"));
  await quiet();
  // The palette reads what it lists once it opens.
  fireEvent.keyDown(window, { key: "k", ctrlKey: true });
  await screen.findByPlaceholderText(/^Search apps, pages and actions/);
  await quiet();
  expect([...new Set(calls)].filter((c) => !ROUTES.has(c))).toEqual([]);
});
