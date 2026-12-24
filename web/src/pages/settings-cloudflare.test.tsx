import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { CloudflareConnection } from "@/lib/cloudflare";
import SettingsCloudflarePage from "@/pages/settings-cloudflare";
import { connection, dnsRecord, notConnected, publication } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { fakeNotifications } from "@/test/notifications";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({
    servers: [
      { id: "s1", name: "home-server" },
      { id: "s2", name: "vps" },
    ],
    loaded: true,
  }),
}));

const TOKEN = "made-up-token-0123456789";
const PERMISSIONS = ["Account: Cloudflare Tunnel, Edit", "Zone: DNS, Edit", "Zone: Zone, Read"];
const apiPath = (name: string) => `/api/v1/cloudflare/${name}`;

let answer: CloudflareConnection;

function renderPage(routes: Record<string, unknown> = {}) {
  const api = fakeAPI({
    [apiPath("get-connection")]: () => answer,
    "/api/v1/alerts/get-active": [],
    "/api/v1/app/get-apps": (_: unknown, q: URLSearchParams) => ({
      apps: q.get("server_id") === "s1" ? [{ id: "a1", name: "Blog" }] : [{ id: "a2", name: "Shop" }],
    }),
    ...routes,
  });
  const { Provider, emit } = fakeNotifications();
  render(
    <MemoryRouter>
      <Provider>
        <SettingsCloudflarePage />
      </Provider>
    </MemoryRouter>,
  );
  return { api, emit, user: userEvent.setup({ delay: null }) };
}

const tokenField = () => screen.findByLabelText("API token");

beforeEach(() => {
  answer = notConnected();
  toast.success.mockReset();
  toast.error.mockReset();
  localStorage.clear();
  sessionStorage.clear();
});
afterEach(() => vi.unstubAllGlobals());

describe("Cloudflare settings, not connected", () => {
  it("lists the three permissions and links to Cloudflare's token page", async () => {
    renderPage();
    const list = await screen.findByRole("list", { name: "Permissions to add" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual(PERMISSIONS);
    const link = screen.getByRole("link", { name: /token page/ });
    expect(link).toHaveAttribute("href", "https://dash.cloudflare.com/profile/api-tokens");
    expect(link).toHaveAttribute("target", "_blank");
  });

  it("says what the Cloudflare account can reach before the token field", async () => {
    renderPage();
    const field = await tokenField();
    const note = screen.getByRole("note");
    expect(note).toHaveTextContent(/anything your servers can reach/);
    expect(note).toHaveTextContent(/any port/);
    expect(note).toHaveTextContent(/other machines on (their|its) network, such as a router/);
    expect(note.compareDocumentPosition(field) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("connects, clears the token and keeps it nowhere", async () => {
    const { api, user } = renderPage({
      [apiPath("connect")]: () => {
        answer = connection();
        return {};
      },
    });
    const field = await tokenField();
    expect(field).toHaveAttribute("type", "password");
    expect(field).toHaveAttribute("autocomplete", "off");
    await user.type(field, `  ${TOKEN} `);
    await user.click(screen.getByRole("button", { name: "Connect" }));
    expect(await screen.findByText("Example Account")).toBeInTheDocument();
    expect(api.posted(apiPath("connect"))).toEqual([{ token: TOKEN }]);
    expect(screen.queryByDisplayValue(new RegExp(TOKEN))).not.toBeInTheDocument();
    expect(JSON.stringify({ ...localStorage, ...sessionStorage })).not.toContain(TOKEN);
    expect(api.calls.map((c) => c.path + c.query).join()).not.toContain(TOKEN);
    expect(toast.success).toHaveBeenCalledWith("Cloudflare connected");
    // The form is gone: the keyboard goes on from the page, not from its top.
    await waitFor(() => expect(document.activeElement?.tagName).toMatch(/^H[1-3]$/));
  });

  it("names missing permissions under the field and keeps the token to try again", async () => {
    const text = "The Cloudflare API token is missing: Zone: DNS, Edit. Add it to the token at Cloudflare and try again.";
    const { user } = renderPage({ [apiPath("connect")]: new Error(text) });
    const field = await tokenField();
    await user.type(field, `${TOKEN}{Enter}`);
    expect(await screen.findByText(text)).toBeInTheDocument();
    expect(field).toHaveAccessibleDescription(text);
    expect(field).toHaveAttribute("aria-invalid", "true");
    expect(field).toHaveFocus();
    expect(field).toHaveValue(TOKEN);
    await user.type(field, "x");
    expect(screen.queryByText(text)).not.toBeInTheDocument();
  });

  it("asks for a token before it calls the API", async () => {
    const { api, user } = renderPage({ [apiPath("connect")]: {} });
    await tokenField();
    await user.click(screen.getByRole("button", { name: "Connect" }));
    expect(await screen.findByText("Paste the API token.")).toBeInTheDocument();
    expect(api.posted(apiPath("connect"))).toEqual([]);
  });

  it("asks for one of several accounts, then connects that one", async () => {
    const { api, user } = renderPage({
      [apiPath("connect")]: (body: unknown) => {
        if (!(body as { account_id?: string }).account_id) {
          return { accounts: [{ id: "acc-1", name: "Family" }, { id: "acc-2", name: "Club" }] };
        }
        answer = connection({ account_name: "Club" });
        return {};
      },
    });
    await user.type(await tokenField(), `${TOKEN}{Enter}`);
    const group = await screen.findByRole("radiogroup", { name: "Which account?" });
    expect(toast.success).not.toHaveBeenCalled();
    const connect = screen.getByRole("button", { name: "Connect" });
    expect(connect).toBeDisabled();
    await user.click(within(group).getByRole("radio", { name: "Club" }));
    await user.click(connect);
    expect(await screen.findByText("Club")).toBeInTheDocument();
    expect(api.posted(apiPath("connect"))).toEqual([{ token: TOKEN }, { token: TOKEN, account_id: "acc-2" }]);
  });

  it("without an encryption key it says to set one, and shows no form", async () => {
    answer = notConnected({ can_connect: false });
    renderPage();
    expect(await screen.findByText("ENCRYPTION_KEY")).toBeInTheDocument();
    expect(screen.queryByLabelText("API token")).not.toBeInTheDocument();
  });

  it("still lists the addresses that wait for an account", async () => {
    answer = notConnected({ publications: [publication({ status: "disconnected" })] });
    renderPage();
    const list = await screen.findByRole("list", { name: "Published addresses" });
    expect(list).toHaveTextContent("Cloudflare not connected");
  });

  it("offers to try again when the connection can't be read", async () => {
    let fail = true;
    const { user } = renderPage({ [apiPath("get-connection")]: () => (fail ? new Error("database is busy") : answer) });
    expect(await screen.findByText(/database is busy/)).toBeInTheDocument();
    fail = false;
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await tokenField()).toBeInTheDocument();
  });
});

describe("Cloudflare settings, connected", () => {
  beforeEach(() => {
    answer = connection({
      zones: [
        { id: "z1", name: "example.com", status: "active" },
        { id: "z2", name: "example.org", status: "pending" },
      ],
      publications: [
        publication(),
        publication({ hostname: "shop.example.org", app_id: "a2", server_id: "s2", status: "conflict", conflict: [dnsRecord({ name: "shop.example.org" })] }),
      ],
    });
  });

  const row = async (hostname: string) =>
    within(await screen.findByRole("list", { name: "Published addresses" }))
      .getAllByRole("listitem")
      .find((li) => li.textContent?.includes(hostname)) as HTMLElement;

  it("shows the account, its domains and where each address leads", async () => {
    renderPage();
    expect(await screen.findByText("Example Account")).toBeInTheDocument();
    const domains = screen.getByRole("list", { name: "Domains" });
    expect(domains).toHaveTextContent("example.com");
    expect(within(domains).getAllByRole("listitem")[1]).toHaveTextContent(/example\.org.*Not active at Cloudflare yet/);
    const blog = await row("blog.example.com");
    await waitFor(() => expect(blog).toHaveTextContent("Blog on home-server"));
    expect(blog).toHaveTextContent("Live");
    expect(within(blog).getByRole("link", { name: /blog\.example\.com/ })).toHaveAttribute("href", "https://blog.example.com");
    expect(within(blog).getByRole("link", { name: "Blog" })).toHaveAttribute("href", "/server/s1/app/a1?tab=configuration");
    const shop = await row("shop.example.org");
    expect(shop).toHaveTextContent("Shop on vps");
    expect(shop).toHaveTextContent("Needs your OK");
  });

  it("replaces the records shown", async () => {
    const { api, user } = renderPage({ [apiPath("replace-records")]: null });
    await user.click(within(await row("shop.example.org")).getByRole("button", { name: /^Replace/ }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Replace" }));
    await waitFor(() =>
      expect(api.posted(apiPath("replace-records"))).toEqual([
        { server_id: "s2", hostname: "shop.example.org", records: answer.publications[1].conflict },
      ]),
    );
  });

  it("reads the domains again", async () => {
    const { api, user } = renderPage({
      [apiPath("refresh-domains")]: () => {
        answer = { ...answer, zones: [...answer.zones, { id: "z3", name: "example.net", status: "active" }] };
        return null;
      },
    });
    await user.click(await screen.findByRole("button", { name: "Refresh" }));
    expect(await screen.findByText("example.net")).toBeInTheDocument();
    expect(api.posted(apiPath("refresh-domains"))).toHaveLength(1);
  });

  it("releases an address whose app is gone, after asking", async () => {
    answer = connection({ publications: [publication({ releasable: true, app_id: "gone" }), publication({ hostname: "wiki.example.com" })] });
    const { api, user } = renderPage({
      [apiPath("release-hostname")]: () => {
        answer = connection({ publications: [] });
        return null;
      },
    });
    expect(await screen.findAllByRole("button", { name: /^Release/ })).toHaveLength(1);
    // Cancel gives the focus back to the button, whatever dialog came before.
    await user.click(screen.getByRole("button", { name: "Disconnect" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    const button = screen.getByRole("button", { name: "Release blog.example.com" });
    await user.click(button);
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(button).toHaveFocus());
    await user.click(button);
    const dialog = await screen.findByRole("alertdialog");
    expect(api.posted(apiPath("release-hostname"))).toEqual([]);
    await user.click(within(dialog).getByRole("button", { name: "Release" }));
    await waitFor(() => expect(api.posted(apiPath("release-hostname"))).toEqual([{ hostname: "blog.example.com" }]));
    await waitFor(() => expect(document.activeElement?.tagName).toMatch(/^H[1-3]$/));
  });

  it("replaces the token in a dialog that clears it", async () => {
    const { api, user } = renderPage({ [apiPath("connect")]: {} });
    const button = await screen.findByRole("button", { name: "Replace token" });
    await user.click(button);
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("API token"), TOKEN);
    await user.click(within(dialog).getByRole("button", { name: "Replace token" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(api.posted(apiPath("connect"))).toEqual([{ token: TOKEN }]);
    await waitFor(() => expect(button).toHaveFocus());
    await user.click(button);
    expect(within(await screen.findByRole("dialog")).getByLabelText("API token")).toHaveValue("");
  });

  it("lists what goes offline before it disconnects, then shows the progress", async () => {
    const { api, user } = renderPage({
      [apiPath("disconnect")]: () => {
        answer = connection({ state: "disconnecting", publications: [publication({ status: "disconnected" })] });
        return { left: [] };
      },
    });
    await user.click(await screen.findByRole("button", { name: "Disconnect" }));
    const dialog = await screen.findByRole("alertdialog");
    const names = within(within(dialog).getByRole("list", { name: "Addresses that stop working" })).getAllByRole("listitem");
    // shop.example.org still leads to its own record: nothing changes for it.
    expect(names.map((li) => li.textContent)).toEqual(["blog.example.com"]);
    expect(within(dialog).queryByRole("button", { name: "Disconnect anyway" })).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByText("Disconnecting…")).toBeInTheDocument();
    expect(api.posted(apiPath("disconnect"))).toEqual([{}]);
    expect(screen.queryByRole("button", { name: /^Disconnect/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Refresh" })).not.toBeInTheDocument();
  });

  it("a refused token offers Disconnect anyway, and keeps what is left in view", async () => {
    const left = ["tunnel winterflow-0123456789abcdef", "DNS record blog.example.com"];
    answer = connection({ state: "unauthorized", error: "Cloudflare does not accept this API token." });
    const { api, user } = renderPage({
      [apiPath("disconnect")]: () => {
        answer = notConnected();
        return { left };
      },
      [apiPath("connect")]: () => {
        answer = connection();
        return {};
      },
    });
    expect(await screen.findByText("Cloudflare does not accept this API token.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Disconnect" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(/by hand/);
    expect(within(dialog).queryByRole("button", { name: "Disconnect" })).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Disconnect anyway" }));
    const list = await screen.findByRole("list", { name: "Left at Cloudflare" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual(left);
    expect(api.posted(apiPath("disconnect"))).toEqual([{ force: true }]);
    // It stays although the account is gone, and after connecting again,
    // until dismissed.
    await user.type(await tokenField(), `${TOKEN}{Enter}`);
    expect(await screen.findByRole("list", { name: "Domains" })).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Left at Cloudflare" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByRole("list", { name: "Left at Cloudflare" })).not.toBeInTheDocument();
  });

  it("says why a disconnect does not get on, and takes a new token", async () => {
    answer = connection({ state: "disconnecting", error: "Cloudflare could not be asked: timeout" });
    renderPage();
    expect(await screen.findByText("Cloudflare could not be asked: timeout")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Replace token" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Disconnect anyway/ })).not.toBeInTheDocument();
  });

  it("reports a refused disconnect and stays open", async () => {
    const { user } = renderPage({ [apiPath("disconnect")]: new Error("The Cloudflare connection was changed meanwhile.") });
    await user.click(await screen.findByRole("button", { name: "Disconnect" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Disconnect" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Couldn't disconnect", { description: "The Cloudflare connection was changed meanwhile." }),
    );
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  });
});

describe("Cloudflare settings, problems", () => {
  const problem = (over: object) => ({
    rule_id: "",
    target_kind: "server",
    metric: "settings.tunnel",
    server_id: "s2",
    app_id: "",
    since: "2026-12-24T07:00:00Z",
    value: 0,
    threshold: 0,
    server_name: "vps",
    app_name: "",
    problem_id: "tunnel.start",
    severity: "error",
    title: "The Cloudflare Tunnel connector can't start.",
    ...over,
  });

  it.each([
    ["connected", () => connection()],
    ["not connected", () => notConnected()],
  ])("shows the servers' tunnel problems when %s", async (_, state) => {
    answer = state();
    const { api } = renderPage({
      "/api/v1/alerts/get-active": [
        problem({}),
        problem({ server_id: "s1", server_name: "home-server", problem_id: "tunnel.ports", title: "Ports are held." }),
        problem({ metric: "settings.ingress", problem_id: "ingress.running", title: "Ingress problem" }),
      ],
    });
    const list = await screen.findByRole("list", { name: "Problems" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "vps: The Cloudflare Tunnel connector can't start.",
      "home-server: Ports are held.",
    ]);
    // Every server's, not the active one's.
    expect(api.calls.find((c) => c.path === "/api/v1/alerts/get-active")?.query).toBe("");
  });
});
