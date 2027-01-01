import { act, render, screen, waitFor, within } from "@testing-library/react";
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
    expect(note).toHaveTextContent(/^Protect your Cloudflare account/);
    expect(note).toHaveTextContent(/any port on your servers/);
    expect(note).toHaveTextContent(/other devices on their network, such as a router/);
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
    expect(field).toHaveAttribute("autocomplete", "new-password");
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

  it("a refused account takes the focus to the reason", async () => {
    const { user } = renderPage({
      [apiPath("connect")]: (body: unknown) =>
        (body as { account_id?: string }).account_id
          ? new Error("The token can't manage tunnels in Club.")
          : { accounts: [{ id: "acc-1", name: "Family" }, { id: "acc-2", name: "Club" }] },
    });
    await user.type(await tokenField(), `${TOKEN}{Enter}`);
    await user.click(await screen.findByRole("radio", { name: "Club" }));
    await user.click(screen.getByRole("button", { name: "Connect" }));
    await waitFor(() => expect(screen.getByText("The token can't manage tunnels in Club.")).toHaveFocus());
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

  it("names an app made while the page is open", async () => {
    let created = false;
    const both = answer.publications;
    answer = { ...answer, publications: [both[1]] };
    const { emit } = renderPage({ "/api/v1/app/get-apps": () => ({ apps: created ? [{ id: "a1", name: "Blog" }, { id: "a2", name: "Shop" }] : [{ id: "a2", name: "Shop" }] }) });
    await screen.findByText("shop.example.org");
    // The address is there before the server's list names its app.
    answer = { ...answer, publications: [publication({ server_id: "s2" }), both[1]] };
    act(() => emit({ type: "cloudflare", payload: { server_id: "s2" } } as never));
    expect(await row("shop.example.org")).toHaveTextContent("Shop on vps");
    await waitFor(async () => expect(await row("blog.example.com")).toHaveTextContent("An app on vps"));
    created = true;
    act(() => emit({ type: "cloudflare", payload: { server_id: "s2" } } as never));
    await waitFor(async () => expect(await row("blog.example.com")).toHaveTextContent("Blog on vps"));
  });

  it("replaces the records shown", async () => {
    const conflict = answer.publications[1].conflict;
    const { api, user } = renderPage({
      // As the API answers once the consent is stored, before the records are replaced.
      [apiPath("replace-records")]: () => {
        answer = { ...answer, publications: [answer.publications[0], { ...answer.publications[1], status: "publishing", conflict: [] }] };
        return null;
      },
    });
    await user.click(within(await row("shop.example.org")).getByRole("button", { name: /^Replace/ }));
    const dialog = await screen.findByRole("alertdialog", { name: "Replace the DNS record of shop.example.org?" });
    expect(dialog).toHaveTextContent("Visitors will reach Shop instead");
    await user.click(within(dialog).getByRole("button", { name: "Replace record" }));
    await waitFor(() =>
      expect(api.posted(apiPath("replace-records"))).toEqual([
        { server_id: "s2", hostname: "shop.example.org", records: conflict },
      ]),
    );
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    const shop = await row("shop.example.org");
    expect(shop).toHaveTextContent("Publishing");
    expect(shop).not.toHaveTextContent("Needs your OK");
    expect(within(shop).queryByRole("button")).not.toBeInTheDocument();
    // The button is gone: the focus stays with its address, not at the page's top.
    await waitFor(() => expect(shop).toContainElement(document.activeElement as HTMLElement));
  });

  it("says what several addresses of a server share once, with one Retry", async () => {
    const error = "The Cloudflare Tunnel connector could not be started: no space left on device";
    const at = (hostname: string, over = {}) => publication({ hostname, status: "connecting", error, ...over });
    answer = connection({
      publications: [at("blog.example.com"), at("docs.example.com"), at("wiki.example.com", { error: "Another." }), at("shop.example.org", { app_id: "a2", server_id: "s2" })],
    });
    const { api, user } = renderPage({
      "/api/v1/alerts/get-active": [
        { server_id: "s1", server_name: "home-server", metric: "settings.tunnel", problem_id: "tunnel.start", title: error, severity: "error" },
      ],
      [apiPath("retry")]: () => {
        answer = connection({ publications: [publication()] });
        return null;
      },
    });
    const blog = await row("blog.example.com");
    expect(blog).toHaveTextContent("Connecting");
    expect(blog).not.toHaveTextContent("no space left");
    expect(within(blog).queryByRole("button")).not.toBeInTheDocument();
    expect(await row("docs.example.com")).not.toHaveTextContent("no space left");
    // Its own error, and the only one of another server, stay in their rows.
    expect(await row("wiki.example.com")).toHaveTextContent("Another.");
    expect(await row("shop.example.org")).toHaveTextContent("no space left");
    // The error names what it is about.
    expect(screen.getByRole("list", { name: "Problems" })).toHaveTextContent("blog.example.com, docs.example.com");
    // What the server reports itself is the same: still one line.
    await waitFor(() => expect(api.calls.some((c) => c.path === "/api/v1/alerts/get-active")).toBe(true));
    expect(screen.getAllByText(`home-server: ${error}`)).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Retry home-server" }));
    expect(api.posted(apiPath("retry"))).toEqual([{ server_id: "s1" }]);
    // The server's own report stays until it clears.
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry home-server" })).not.toBeInTheDocument());
  });

  it("says a refused token in the account box only", async () => {
    const gone = "Cloudflare no longer accepts the stored API token.";
    const at = (hostname: string, error = `${gone} Replace the token in Settings, Cloudflare.`) => publication({ hostname, status: "error", error });
    answer = connection({
      state: "unauthorized",
      error: `${gone} It may have expired or been revoked.`,
      publications: [at("blog.example.com"), at("docs.example.com"), at("wiki.example.com", "No such domain.")],
    });
    renderPage();
    expect(await row("blog.example.com")).toHaveTextContent("Error");
    expect(await row("wiki.example.com")).toHaveTextContent("No such domain.");
    expect(screen.getAllByText(/no longer accepts the stored API token/)).toHaveLength(1);
    expect(screen.queryByRole("list", { name: "Problems" })).not.toBeInTheDocument();
  });

  it("points to the apps while nothing is published", async () => {
    answer = connection({ publications: [] });
    renderPage();
    expect(await screen.findByRole("link", { name: "apps" })).toHaveAttribute("href", "/server/s1");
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
    // A save may not have arrived yet, or never will: only the report is known.
    expect(dialog).toHaveTextContent("home-server hasn't reported an app with the address blog.example.com");
    expect(dialog).not.toHaveTextContent(/any more/);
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
    expect(dialog).toHaveTextContent("The new token must be for Example Account");
    await user.type(within(dialog).getByLabelText("API token"), TOKEN);
    await user.click(within(dialog).getByRole("button", { name: "Replace token" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(api.posted(apiPath("connect"))).toEqual([{ token: TOKEN }]);
    await waitFor(() => expect(button).toHaveFocus());
    await user.click(button);
    expect(within(await screen.findByRole("dialog")).getByLabelText("API token")).toHaveValue("");
  });

  it("keeps the token dialog open while the token is checked", async () => {
    let finish = () => {};
    const { user } = renderPage({ [apiPath("connect")]: () => new Error("Try later.") });
    const plain = globalThis.fetch;
    vi.stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      if (String(url).includes("cloudflare/connect")) await new Promise<void>((r) => (finish = r));
      return plain(url, init);
    });
    await user.click(await screen.findByRole("button", { name: "Replace token" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("API token"), `${TOKEN}{Enter}`);
    expect(await within(dialog).findByText("Checking the token…")).toBeInTheDocument();
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toHaveAttribute("data-state", "open");
    finish();
    expect(await within(dialog).findByText("Try later.")).toBeInTheDocument();
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("without its key it says to bring the old one back, or to set one and replace the token", async () => {
    answer = connection({ can_connect: false });
    renderPage();
    const key = await screen.findByText("ENCRYPTION_KEY");
    expect(key.closest("div")).toHaveTextContent(/previous ENCRYPTION_KEY/);
    expect(key.closest("div")).toHaveTextContent(/set a new one, restart Winterflow, then replace the token/);
    expect(screen.queryByRole("button", { name: "Replace token" })).not.toBeInTheDocument();
  });

  it("tells a screen reader what changed, in one place", async () => {
    const { emit } = renderPage();
    // Mounted before there is anything to say, so the first change is announced too.
    const status = screen.getByRole("status", { name: "Cloudflare status" });
    await waitFor(() => expect(status).toHaveTextContent("Published addresses: Live 1, Needs your OK 1."));
    answer = connection({ state: "unauthorized", error: "Cloudflare does not accept this API token." });
    emit({ type: "cloudflare", ref: "" });
    await waitFor(() => expect(status).toHaveTextContent("Cloudflare no longer accepts the token. Published addresses: Live 1."));
    answer = connection({ state: "disconnecting", publications: [] });
    emit({ type: "cloudflare", ref: "" });
    await waitFor(() => expect(status).toHaveTextContent(/^Disconnecting from Cloudflare\.$/));
    answer = connection({ state: "disconnecting", error: "timeout", publications: [] });
    emit({ type: "cloudflare", ref: "" });
    await waitFor(() => expect(status).toHaveTextContent("Disconnecting from Cloudflare failed, Winterflow keeps trying."));
    answer = notConnected();
    emit({ type: "cloudflare", ref: "" });
    await waitFor(() => expect(status).toHaveTextContent("Cloudflare is not connected."));
    expect(screen.getAllByRole("status")).toEqual([status]);
  });

  it("a conflict asks for nothing while disconnecting", async () => {
    answer = { ...answer, state: "disconnecting" };
    renderPage();
    const shop = await row("shop.example.org");
    expect(shop).toHaveTextContent("Cloudflare not connected");
    expect(shop).not.toHaveTextContent("Needs your OK");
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
    expect(screen.getByText(/^Disconnecting from/, { selector: "p:not([role=status])" })).toHaveTextContent("Disconnecting from Example Account");
    expect(screen.queryByText(/^Connected to/)).not.toBeInTheDocument();
    expect(screen.queryByRole("note")).not.toBeInTheDocument();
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
    expect(dialog).toHaveTextContent(/remove what is left yourself/);
    expect(within(dialog).queryByRole("button", { name: "Disconnect" })).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Disconnect anyway" }));
    const list = await screen.findByRole("list", { name: "Left at Cloudflare" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual(left);
    expect(api.posted(apiPath("disconnect"))).toEqual([{ force: true }]);
    await user.click(screen.getByRole("button", { name: "Copy list" }));
    expect(await navigator.clipboard.readText()).toBe(left.join("\n"));
    // It stays although the account is gone, and after connecting again,
    // until dismissed.
    await user.type(await tokenField(), `${TOKEN}{Enter}`);
    expect(await screen.findByRole("list", { name: "Domains" })).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Left at Cloudflare" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByRole("list", { name: "Left at Cloudflare" })).not.toBeInTheDocument();
  });

  it("a disconnect that fails says why, takes a new token, and can be ended by hand", async () => {
    answer = connection({ state: "disconnecting", error: "Cloudflare could not be reached: it did not answer in time. Winterflow tries again." });
    const { api, user } = renderPage({
      [apiPath("disconnect")]: () => {
        answer = notConnected();
        return { left: ["DNS record blog.example.com"] };
      },
    });
    expect(await screen.findByText("Cloudflare could not be reached: it did not answer in time. Winterflow tries again.")).toBeInTheDocument();
    // The error says it already.
    expect(screen.queryByText(/keeps trying\. If/)).not.toBeInTheDocument();
    expect(screen.getByText(/^If the token no longer works, replace it/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Replace token" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Disconnect anyway" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveAccessibleName("Disconnect without cleaning up?");
    // The error may pass: this must not read as a refused token.
    expect(dialog).toHaveTextContent(/^Disconnect without cleaning up\?If you do this, Winterflow stops trying to remove/);
    expect(dialog).toHaveTextContent(/still trying/);
    expect(dialog).toHaveTextContent(/remove what is left yourself/);
    expect(dialog).not.toHaveTextContent(/no longer accepts/);
    expect(api.posted(apiPath("disconnect"))).toEqual([]);
    await user.click(within(dialog).getByRole("button", { name: "Disconnect anyway" }));
    expect(await screen.findByRole("list", { name: "Left at Cloudflare" })).toHaveTextContent("DNS record blog.example.com");
    expect(api.posted(apiPath("disconnect"))).toEqual([{ force: true }]);
  });

  it("offers Disconnect anyway in the dialog once Winterflow said it can't clean up", async () => {
    // As the API words it (the contract tests pin "disconnect anyway").
    const refusal =
      "Cloudflare no longer accepts the stored API token, so what Winterflow made there can't be removed. " +
      "Replace the token first, or disconnect anyway and remove it by hand.";
    const { api, user } = renderPage({
      [apiPath("disconnect")]: (body: unknown) => {
        if (!(body as { force?: boolean }).force) return new Error(refusal);
        answer = notConnected();
        return { left: ["tunnel winterflow-0123456789abcdef"] };
      },
    });
    const open = await screen.findByRole("button", { name: "Disconnect" });
    await user.click(open);
    let dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Disconnect" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(refusal);
    expect(toast.error).not.toHaveBeenCalled();
    expect(dialog).toHaveTextContent(/list of it/);
    // Another opening starts over: the token may have been replaced.
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    await user.click(open);
    dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Disconnect" }));
    await user.click(await within(dialog).findByRole("button", { name: "Disconnect anyway" }));
    expect(await screen.findByRole("list", { name: "Left at Cloudflare" })).toHaveTextContent("tunnel winterflow-0123456789abcdef");
    expect(api.posted(apiPath("disconnect"))).toEqual([{}, {}, { force: true }]);
  });

  it("adds to the list of what is left, never replaces it", async () => {
    answer = connection({ state: "unauthorized" });
    let left = ["tunnel winterflow-0123456789abcdef", "DNS record blog.example.com"];
    const { emit, user } = renderPage({
      [apiPath("disconnect")]: () => {
        answer = notConnected();
        return { left };
      },
    });
    const force = async () => {
      await user.click(await screen.findByRole("button", { name: "Disconnect" }));
      await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: /^Disconnect/ }));
      await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    };
    const items = () => within(screen.getByRole("list", { name: "Left at Cloudflare" })).getAllByRole("listitem").map((li) => li.textContent);
    await force();
    expect(items()).toEqual(left);
    const first = left;
    left = ["DNS record blog.example.com", "DNS record shop.example.org"];
    answer = connection({ state: "unauthorized" });
    emit({ type: "cloudflare", ref: "" });
    await force();
    expect(items()).toEqual([...first, "DNS record shop.example.org"]);
    // A plain disconnect leaves nothing, and says nothing about the earlier ones.
    left = [];
    answer = connection();
    emit({ type: "cloudflare", ref: "" });
    await force();
    expect(items()).toHaveLength(3);
  });

  it.each<[string, () => CloudflareConnection, boolean]>([
    ["a refused token", () => connection({ state: "unauthorized", error: "Cloudflare no longer accepts the stored API token. It may have expired or been revoked." }), false],
    ["a failing disconnect", () => connection({ state: "disconnecting", error: "timeout" }), false],
    ["a disconnect Winterflow couldn't start", () => connection(), true],
  ])("never forgets a connection repaired while the question is open: %s", async (_, broken, ask) => {
    answer = broken();
    const { api, emit, user } = renderPage({ [apiPath("disconnect")]: new Error("Or disconnect anyway.") });
    await user.click(await screen.findByRole("button", { name: /^Disconnect/ }));
    const dialog = await screen.findByRole("alertdialog");
    if (ask) await user.click(within(dialog).getByRole("button", { name: "Disconnect" }));
    expect(await within(dialog).findByRole("button", { name: "Disconnect anyway" })).toBeInTheDocument();
    // A teammate replaced the token: the domains were read with the new one.
    answer = connection({ zones_at: "2026-12-24T08:30:00Z" });
    emit({ type: "cloudflare", ref: "" });
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(toast.error).toHaveBeenCalledWith("The Cloudflare connection was changed meanwhile", expect.anything());
    expect(api.posted(apiPath("disconnect"))).toEqual(ask ? [{}] : []);
    await user.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(within(await screen.findByRole("alertdialog")).queryByRole("button", { name: "Disconnect anyway" })).not.toBeInTheDocument();
  });

  it("stays open when Winterflow reads the domains again by itself", async () => {
    const { emit, user } = renderPage({ [apiPath("disconnect")]: new Error("Or disconnect anyway.") });
    await user.click(await screen.findByRole("button", { name: "Disconnect" }));
    const dialog = await screen.findByRole("alertdialog");
    answer = connection({ account_name: "Read again", zones_at: "2026-12-24T08:30:00Z" });
    emit({ type: "cloudflare", ref: "" });
    expect(await screen.findByText("Read again")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Disconnect" }));
    expect(await within(dialog).findByRole("button", { name: "Disconnect anyway" })).toBeInTheDocument();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("reports a refused disconnect and stays open", async () => {
    const { user } = renderPage({ [apiPath("disconnect")]: new Error("The Cloudflare connection was changed meanwhile.") });
    await user.click(await screen.findByRole("button", { name: "Disconnect" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Disconnect" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Couldn't disconnect", { description: "The Cloudflare connection was changed meanwhile." }),
    );
    // Any other refusal is no reason to leave things behind.
    expect(within(screen.getByRole("alertdialog")).queryByRole("button", { name: "Disconnect anyway" })).not.toBeInTheDocument();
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
