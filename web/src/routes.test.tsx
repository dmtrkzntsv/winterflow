import { render, screen } from "@testing-library/react";
import { useEffect, type ReactNode } from "react";
import { Outlet, RouterProvider, createMemoryRouter, useLocation, useParams } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { AppLayout } from "@/layouts/app-layout";
import { problemPath } from "@/lib/server-settings";
import { appRoutes } from "@/routes";
import { connectInstance } from "@/test/instance";

type FakeServer = { id: string; name: string; features?: Record<string, boolean> };
const ALPHA: FakeServer = { id: "s1", name: "Alpha", features: { ingress: true } };
let servers: FakeServer[] = [ALPHA];
let mustChangePassword = false;

vi.mock("@/context/use-servers", () => ({
  useServers: () => ({
    servers,
    activeServer: servers[0] ?? null,
    activeServerId: servers[0]?.id ?? null,
    loading: false,
    refresh: vi.fn(),
  }),
}));
vi.mock("@/context/use-profile", () => ({
  useProfile: () => ({
    profile: { user_id: "u1", name: "Ann", email: "ann@example.test", must_change_password: mustChangePassword },
  }),
}));

// The shell around the pages is not under test here.
vi.mock("@/components/command-palette", () => ({ CommandPalette: () => null }));
vi.mock("@/components/app-sidebar", () => ({ AppSidebar: () => null }));
vi.mock("@/components/alerts/alert-toasts", () => ({ AlertToasts: () => null }));
vi.mock("@/components/new-app/create-outcomes", () => ({ CreateOutcomes: () => null }));
vi.mock("@/components/server-creation-dialog", () => ({ ServerSelectionDialog: () => null }));
vi.mock("@/components/new-app/new-app-dialog-provider", () => ({
  NewAppDialogProvider: ({ children }: { children: ReactNode }) => children,
}));

// Every page is a stub naming itself: this test is about which page an
// address opens.
vi.mock("@/pages/home", () => ({ default: () => <p>apps page</p> }));
vi.mock("@/pages/app-details", () => ({ default: () => <p>app page</p> }));
vi.mock("@/pages/monitoring", () => ({ default: () => <p>monitoring page</p> }));
vi.mock("@/pages/new-app", () => ({
  default: function NewAppStub() {
    return <p>new app page {new URLSearchParams(useLocation().search).get("from") ?? "chooser"}</p>;
  },
}));
vi.mock("@/pages/inbox", () => ({ default: () => <p>inbox page</p> }));
vi.mock("@/pages/runs", () => ({ default: () => <p>runs page</p> }));
vi.mock("@/pages/org-members", () => ({
  default: ({ section }: { section?: string }) => <p>org page {section}</p>,
}));
vi.mock("@/pages/org-templates", () => ({ default: () => <p>templates page</p> }));
vi.mock("@/pages/template-page", () => ({
  default: function TemplateStub() {
    return <p>template page {useParams().templateId ?? "new"}</p>;
  },
}));
vi.mock("@/pages/server-settings", () => ({
  ServerGeneralPage: () => <p>server general</p>,
  ServerAgentPage: () => <p>server agent</p>,
  ServerDomainsPage: () => <p>server domains</p>,
  ServerStoragesPage: () => <p>server storages</p>,
  ServerDockerPage: () => <p>server docker</p>,
  ServerRecoveryKeysPage: () => <p>recovery keys page</p>,
}));
vi.mock("@/pages/settings-notifications", () => ({ default: () => <p>notifications page</p> }));
vi.mock("@/pages/settings-shared-variables", () => ({ default: () => <p>shared variables page</p> }));
vi.mock("@/pages/settings-cloudflare", () => ({ default: () => <p>cloudflare page</p> }));
vi.mock("@/pages/user-password", () => ({ default: () => <p>password page</p> }));
vi.mock("@/pages/user-tokens", () => ({ default: () => <p>tokens page</p> }));
vi.mock("@/pages/user-identities", () => ({ default: () => <p>identities page</p> }));
vi.mock("@/pages/user-connected-apps", () => ({ default: () => <p>connected apps page</p> }));
vi.mock("@/lib/auth-state", () => ({
  loadAuthState: async () => ({ bootstrap: false, registrationEnabled: false, providers: [], oauthServer: false }),
}));

let visited: string[] = [];

function Where() {
  const { pathname, search, hash } = useLocation();
  const here = pathname + search + hash;
  useEffect(() => {
    visited.push(here);
  }, [here]);
  return <span data-testid="at">{here}</span>;
}

function renderAt(url: string, { shell = false } = {}) {
  const router = createMemoryRouter(
    [
      {
        element: (
          <>
            <Outlet />
            <Where />
          </>
        ),
        children: shell ? [{ element: <AppLayout />, children: appRoutes }] : appRoutes,
      },
    ],
    { initialEntries: [url] },
  );
  return render(<RouterProvider router={router} />);
}

const at = () => screen.getByTestId("at");

describe("route table", () => {
  beforeEach(() => {
    visited = [];
  });
  afterEach(() => {
    servers = [ALPHA];
    mustChangePassword = false;
  });

  it.each([
    ["/server/s1", "apps page"],
    ["/server/s1/new", "new app page chooser"],
    ["/server/s1/new?from=compose", "new app page compose"],
    ["/server/s1/new?from=template", "new app page template"],
    ["/server/s1/new?from=git", "new app page git"],
    ["/server/s1/app/a1", "app page"],
    ["/server/s1/monitoring", "monitoring page"],
    ["/server/s1/settings/general", "server general"],
    ["/server/s1/settings/agent", "server agent"],
    ["/server/s1/settings/domains", "server domains"],
    ["/server/s1/settings/storages", "server storages"],
    ["/server/s1/settings/docker", "server docker"],
    ["/inbox", "inbox page"],
    ["/runs", "runs page"],
    ["/runs?server=s1&app=a1", "runs page"],
    ["/templates", "templates page"],
    ["/templates/new", "template page new"],
    ["/templates/t1", "template page t1"],
    ["/settings/organization", "org page organization"],
    ["/settings/members", "org page members"],
    ["/settings/variables", "shared variables page"],
    ["/settings/cloudflare", "cloudflare page"],
    ["/settings/notifications", "notifications page"],
    ["/settings/password", "password page"],
    ["/settings/tokens", "tokens page"],
    ["/settings/identities", "identities page"],
    ["/settings/connected-apps", "connected apps page"],
  ])("opens %s", async (url, page) => {
    renderAt(url);
    expect(await screen.findByText(page)).toBeInTheDocument();
    expect(at()).toHaveTextContent(url);
  });

  it("the Agent page opens at its address", async () => {
    // A settings problem's entry opens the page that fixes it.
    renderAt(problemPath("s1", "backups"));
    expect(await screen.findByText("server agent")).toBeInTheDocument();
    expect(at()).toHaveTextContent("/server/s1/settings/agent");
  });

  it("opens Domains for an ingress problem", async () => {
    renderAt(problemPath("s1", "ingress"));
    expect(await screen.findByText("server domains")).toBeInTheDocument();
  });

  it("opens the Cloudflare page for a tunnel problem", async () => {
    renderAt(problemPath("s1", "tunnel"));
    expect(await screen.findByText("cloudflare page")).toBeInTheDocument();
  });

  it("keeps the alert e-mails' deep links as they are", async () => {
    renderAt("/server/s1/app/a1?tab=metrics");
    expect(await screen.findByText("app page")).toBeInTheDocument();
    expect(at()).toHaveTextContent("/server/s1/app/a1?tab=metrics");
  });

  it.each([
    ["/", "/server/s1", "apps page"],
    ["/settings", "/server/s1/settings/general", "server general"],
    ["/server/s1/settings", "/server/s1/settings/general", "server general"],
    ["/server/s1/settings?tab=agent", "/server/s1/settings/general", "server general"],
    ["/server/s1/settings?tab=registries", "/server/s1/settings/docker", "server docker"],
    ["/server/s1/settings?tab=networks", "/server/s1/settings/docker", "server docker"],
    ["/server/s1/settings?tab=volumes", "/server/s1/settings/docker", "server docker"],
    ["/server/s1/settings?tab=domains", "/server/s1/settings/domains", "server domains"],
    ["/server/s1/settings?tab=storages", "/server/s1/settings/storages", "server storages"],
    ["/server/s1/settings?tab=variables", "/settings/variables", "shared variables page"],
    ["/server/s1/create-app", "/server/s1/new?from=compose", "new app page compose"],
    ["/server/s1/create-app/template", "/server/s1/new?from=template", "new app page template"],
    ["/org/members", "/settings/members", "org page members"],
    ["/org/variables", "/settings/variables", "shared variables page"],
    ["/org/alerts", "/inbox", "inbox page"],
    ["/org/alerts?tab=history", "/inbox", "inbox page"],
    ["/org/alerts?tab=rules", "/settings/notifications", "notifications page"],
    ["/org/alerts?tab=channels", "/settings/notifications", "notifications page"],
    ["/org/templates", "/templates", "templates page"],
    ["/org/templates/new", "/templates/new", "template page new"],
    ["/org/templates/t1", "/templates/t1", "template page t1"],
    ["/org/templates/t1#versions", "/templates/t1#versions", "template page t1"],
    ["/user/password", "/settings/password", "password page"],
    ["/user/tokens", "/settings/tokens", "tokens page"],
    ["/user/identities", "/settings/identities", "identities page"],
    ["/user/connected-apps", "/settings/connected-apps", "connected apps page"],
  ])("sends %s to %s", async (from, to, page) => {
    renderAt(from);
    expect(await screen.findByText(page)).toBeInTheDocument();
    expect(at().textContent).toBe(to);
  });

  // The old ?tab= only chose the target: it must not follow to a page that
  // would read it as one of its own tabs. Other parameters stay.
  it.each([
    ["/org/alerts?tab=rules", "/settings/notifications", "notifications page"],
    ["/org/alerts?tab=history&x=1", "/inbox?x=1", "inbox page"],
    ["/server/s1/settings?tab=volumes", "/server/s1/settings/docker", "server docker"],
    ["/server/s1/settings?tab=volumes&x=1", "/server/s1/settings/docker?x=1", "server docker"],
    ["/server/s1/create-app?tab=x&y=2", "/server/s1/new?from=compose&y=2", "new app page compose"],
    ["/org/members?tab=x", "/settings/members", "org page members"],
    ["/org/templates/t1?tab=x#versions", "/templates/t1#versions", "template page t1"],
    ["/org/templates/t1?tab=editor", "/templates/t1", "template page t1"],
  ])("sends %s to %s without a stale tab", async (from, to, page) => {
    renderAt(from);
    expect(await screen.findByText(page)).toBeInTheDocument();
    expect(at().textContent).toBe(to);
    expect(at().textContent).not.toContain("tab=");
  });

  // The template page's tabs were renamed: an old link names the new tab.
  it.each([
    ["/org/templates/t1?tab=instances", "/templates/t1?tab=apps"],
    ["/org/templates/t1?tab=revisions", "/templates/t1?tab=versions"],
    ["/org/templates/t1?tab=revisions&x=1#top", "/templates/t1?tab=versions&x=1#top"],
  ])("sends %s to %s", async (from, to) => {
    renderAt(from);
    expect(await screen.findByText("template page t1")).toBeInTheDocument();
    expect(at().textContent).toBe(to);
  });

  it("opens the organization's settings at /settings while there is no server", async () => {
    servers = [];
    renderAt("/settings");
    expect(await screen.findByText("org page organization")).toBeInTheDocument();
  });

  it.each(["/nowhere", "/server/s1/settings/nope", "/org/nothing"])("answers %s with Page not found", async (url) => {
    renderAt(url);
    expect(await screen.findByText("Page not found")).toBeInTheDocument();
  });

  describe("a user on a temporary password", () => {
    beforeEach(() => {
      mustChangePassword = true;
    });

    it("goes from /user/password to /settings/password in one hop, without a loop", async () => {
      renderAt("/user/password", { shell: true });
      expect(await screen.findByText("password page")).toBeInTheDocument();
      expect(visited).toEqual(["/user/password", "/settings/password"]);
    });

    it("is sent from any other page to /settings/password and stays there", async () => {
      renderAt("/server/s1", { shell: true });
      expect(await screen.findByText("password page")).toBeInTheDocument();
      expect(visited).toEqual(["/server/s1", "/settings/password"]);
    });
  });

  describe("on a server connected to the cloud", () => {
    it.each([
      "/templates",
      "/templates/new",
      "/templates/t1",
      "/server/s1/new?from=template",
      "/settings/organization",
      "/settings/members",
      "/settings/cloudflare",
      "/settings/notifications",
      "/settings/password",
      "/settings/tokens",
      "/settings/identities",
      "/settings/connected-apps",
      "/org/members",
      "/user/tokens",
    ])("says at %s that this is managed in the cloud", async (url) => {
      connectInstance();
      renderAt(url);
      expect(await screen.findByText("This is managed in Winterflow cloud.")).toBeInTheDocument();
    });

    it.each([
      ["/server/s1", "apps page"],
      ["/server/s1/new?from=compose", "new app page compose"],
      ["/server/s1/app/a1", "app page"],
      ["/server/s1/monitoring", "monitoring page"],
      ["/inbox", "inbox page"],
      ["/runs", "runs page"],
      ["/server/s1/settings/general", "server general"],
      ["/server/s1/settings/recovery-keys", "recovery keys page"],
      ["/settings/variables", "shared variables page"],
    ])("opens %s", async (url, page) => {
      connectInstance();
      renderAt(url);
      expect(await screen.findByText(page)).toBeInTheDocument();
    });

    it("opens the shared variables at /settings while the server isn't known", async () => {
      connectInstance();
      servers = [];
      renderAt("/settings");
      expect(await screen.findByText("shared variables page")).toBeInTheDocument();
    });
  });
});
