import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { AppsProvider } from "@/context/apps-context";
import { NotificationsContext } from "@/context/notifications-context-base";
import { CommandPaletteProvider } from "@/context/palette-context";
import AppDetailsPage from "@/pages/app-details";
import { publication, publications } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { quietNotifications } from "@/test/notifications";

vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true }) }));
vi.mock("@/context/use-servers", () => ({ useServers: () => ({ activeServerId: "s1", servers: [{ id: "s1", name: "home-server" }] }) }));
vi.mock("@/context/use-backups", () => ({ useBackups: () => ({ runBackup: vi.fn() }) }));
vi.mock("@/components/alerts/firing-banner", () => ({ FiringBanner: () => null }));
vi.mock("@/components/stale-vars-badge", () => ({ StaleVarsBadge: () => null }));
// The editor holds its edits itself: they are gone once it is unmounted.
vi.mock("@/components/app-editor-panel", () => ({ AppEditorPanel: () => <input aria-label="Edits" /> }));

const GET_APPS = "/api/v1/app/get-apps";
const APP = {
  id: "a1",
  server_id: "s1",
  name: "Blog",
  version: "1",
  icon: "",
  color: "",
  created_at: "",
  domains: [{ domain: "blog.example.com", ssl: true, kind: "route", via: "cloudflare" }],
};

beforeEach(() => localStorage.clear());
afterEach(() => vi.unstubAllGlobals());

it("keeps unsaved edits when an address goes away and the apps can't be read again", async () => {
  let list = [publication({ status: "removing" })];
  let down = false;
  const api = fakeAPI({
    [GET_APPS]: () => (down ? new Error("unavailable") : { apps: [APP] }),
    "/api/v1/app/get-apps-status": { apps: [] },
    "/api/v1/app/refresh-apps": {},
    "/api/v1/cloudflare/get-publications": () => publications({ publications: list }),
  });
  const reads = () => api.calls.filter((c) => c.path === GET_APPS).length;
  const router = createMemoryRouter([{ path: "/app/:appId", element: <AppDetailsPage /> }], { initialEntries: ["/app/a1?tab=configuration"] });
  render(
    <NotificationsContext.Provider value={quietNotifications}>
      <AppsProvider>
        <CommandPaletteProvider>
          <RouterProvider router={router} />
        </CommandPaletteProvider>
      </AppsProvider>
    </NotificationsContext.Provider>,
  );
  await userEvent.type(await screen.findByLabelText("Edits"), "mine");
  await waitFor(() => expect(api.calls.some((c) => c.path === "/api/v1/cloudflare/get-publications")).toBe(true));
  await act(async () => {});
  const before = reads();
  list = [];
  down = true;
  act(() => void document.dispatchEvent(new Event("visibilitychange")));
  await waitFor(() => expect(reads()).toBe(before + 1));
  await act(async () => {});
  expect(screen.getByLabelText("Edits")).toHaveValue("mine");
  expect(screen.queryByText("App not found")).not.toBeInTheDocument();
});
