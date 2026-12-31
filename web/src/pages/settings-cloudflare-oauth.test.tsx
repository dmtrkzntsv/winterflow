import { StrictMode } from "react";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { CloudflareConnection } from "@/lib/cloudflare";
import SettingsCloudflarePage from "@/pages/settings-cloudflare";
import { connection, notConnected, publication } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { fakeNotifications } from "@/test/notifications";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));
const leaveTo = vi.hoisted(() => vi.fn());
vi.mock("@/lib/leave", () => ({ leaveTo }));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ servers: [{ id: "s1", name: "home-server" }], loaded: true }),
}));

const START = "/api/v1/cloudflare/start-oauth";
const CONNECT = "/api/v1/cloudflare/connect-oauth";
const PAGE = "/settings/cloudflare";

let answer: CloudflareConnection;

function Address() {
  const at = useLocation();
  return <span data-testid="address">{at.pathname + at.search}</span>;
}

function renderPage(query = "", routes: Record<string, unknown> = {}) {
  const api = fakeAPI({
    "/api/v1/cloudflare/get-connection": () => answer,
    "/api/v1/alerts/get-active": [],
    "/api/v1/app/get-apps": { apps: [{ id: "a1", name: "Blog" }] },
    ...routes,
  });
  const { Provider, emit } = fakeNotifications();
  render(
    <StrictMode>
      <MemoryRouter initialEntries={[PAGE + query]}>
        <Provider>
          <SettingsCloudflarePage />
          <Address />
        </Provider>
      </MemoryRouter>
    </StrictMode>,
  );
  return { api, emit, user: userEvent.setup({ delay: null }) };
}

// connects answers connect-oauth and changes what the page reads next.
const connects = (over: Partial<CloudflareConnection> = {}) => () => {
  answer = connection({ auth: "oauth", can_oauth: true, ...over });
  return {};
};

beforeEach(() => {
  answer = notConnected({ can_oauth: true });
  toast.success.mockReset();
  toast.error.mockReset();
  leaveTo.mockReset();
});
afterEach(() => vi.unstubAllGlobals());

describe("connecting with Cloudflare", () => {
  it("sends the browser to Cloudflare", async () => {
    const { user } = renderPage("", { [START]: { url: "https://dash.example.com/oauth2/auth?x=1" } });
    await user.click(await screen.findByRole("button", { name: "Connect with Cloudflare" }));
    await waitFor(() => expect(leaveTo).toHaveBeenCalledWith("https://dash.example.com/oauth2/auth?x=1"));
    expect(screen.getByRole("button", { name: "Opening Cloudflare…" })).toBeDisabled();
    // The browser's back button shows the page as it was left.
    act(() => void window.dispatchEvent(Object.assign(new Event("pageshow"), { persisted: true })));
    expect(screen.getByRole("button", { name: "Connect with Cloudflare" })).toBeEnabled();
  });

  it("says why it can't start", async () => {
    const { user } = renderPage("", { [START]: new Error("Not set up here.") });
    await user.click(await screen.findByRole("button", { name: "Connect with Cloudflare" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Not set up here.");
    expect(leaveTo).not.toHaveBeenCalled();
  });

  it("still takes an API token", async () => {
    const { user } = renderPage();
    await user.click(await screen.findByRole("button", { name: "Use an API token instead" }));
    expect(screen.getByLabelText("API token")).toHaveFocus();
    await user.click(screen.getByRole("button", { name: "Connect with Cloudflare instead" }));
    expect(screen.queryByLabelText("API token")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Connect with Cloudflare" })).toHaveFocus();
  });

  it("keeps the token form while the token is checked", async () => {
    const { api, user } = renderPage();
    await user.click(await screen.findByRole("button", { name: "Use an API token instead" }));
    await user.type(screen.getByLabelText("API token"), "a-token");
    api.fetchMock.mockImplementationOnce(() => new Promise(() => {}));
    await user.click(screen.getByRole("button", { name: "Connect" }));
    expect(await screen.findByRole("button", { name: "Connect with Cloudflare instead" })).toBeDisabled();
  });

  it("offers only the token where it is not set up", async () => {
    answer = notConnected();
    renderPage();
    expect(await screen.findByLabelText("API token")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Connect with Cloudflare/ })).not.toBeInTheDocument();
  });
});

describe("coming back from Cloudflare", () => {
  it("connects once and takes the grant out of the address", async () => {
    const { api } = renderPage("?grant=g1", { [CONNECT]: connects() });
    expect(await screen.findByText("Example Account")).toBeInTheDocument();
    expect(api.posted(CONNECT)).toEqual([{ grant_id: "g1" }]);
    expect(toast.success).toHaveBeenCalledExactlyOnceWith("Cloudflare connected");
    expect(screen.getByTestId("address")).toHaveTextContent(/^\/settings\/cloudflare$/);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("opens no dialog when the event is faster than the answer", async () => {
    let finish = () => {};
    const { api, emit } = renderPage("?grant=g1", { [CONNECT]: connects() });
    const plain = globalThis.fetch;
    vi.stubGlobal("fetch", async (url: string, init?: RequestInit) => {
      if (!String(url).includes(CONNECT)) return plain(url, init);
      const out = await plain(url, init);
      await new Promise<void>((r) => (finish = r));
      return out;
    });
    expect(await screen.findByText("Checking the account…")).toBeInTheDocument();
    await waitFor(() => expect(answer.connected).toBe(true));
    act(() => emit({ type: "cloudflare", ref: "" }));
    expect(await screen.findByText("Example Account")).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await act(async () => finish());
    await waitFor(() => expect(toast.success).toHaveBeenCalledOnce());
    expect(api.posted(CONNECT)).toHaveLength(1);
  });

  it("asks for one of several accounts", async () => {
    const { api, user } = renderPage("?grant=g1", {
      [CONNECT]: (body: unknown) => {
        const { account_id } = body as { account_id?: string };
        if (!account_id) return { accounts: [{ id: "acc-1", name: "Family" }, { id: "acc-2", name: "Club" }] };
        return account_id === "acc-1" ? new Error("Winterflow's access is missing something.") : connects({ account_name: "Club" })();
      },
    });
    const group = await screen.findByRole("radiogroup", { name: "Which account?" });
    const connect = screen.getByRole("button", { name: "Connect" });
    expect(connect).toBeDisabled();
    await user.click(within(group).getByRole("radio", { name: "Family" }));
    await user.click(connect);
    // A refused choice says why, and another can be made.
    expect(await screen.findByText("Winterflow's access is missing something.")).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: "Club" }));
    await user.click(screen.getByRole("button", { name: "Connect" }));
    expect(await screen.findByText("Club")).toBeInTheDocument();
    expect(api.posted(CONNECT)).toEqual([{ grant_id: "g1" }, { grant_id: "g1", account_id: "acc-1" }, { grant_id: "g1", account_id: "acc-2" }]);
  });

  it("starts again after a refusal", async () => {
    renderPage("?grant=g1", { [CONNECT]: new Error("This access from Cloudflare can't be used any more.") });
    expect(await screen.findByRole("alert")).toHaveTextContent("can't be used any more");
    expect(screen.getByRole("button", { name: "Connect with Cloudflare" })).toBeEnabled();
  });

  it.each([
    ["denied", /wasn't allowed/],
    ["expired", /took too long/],
    ["no_refresh", /Use an API token instead/],
    ["failed", /didn't complete the sign-in/],
    ["<b>", /didn't complete the sign-in/],
  ])("explains %s", async (code, text) => {
    const { api } = renderPage(`?cloudflare_error=${encodeURIComponent(code)}`);
    expect(await screen.findByRole("alert")).toHaveTextContent(text);
    expect(screen.getByTestId("address")).toHaveTextContent(/^\/settings\/cloudflare$/);
    expect(api.posted(CONNECT)).toEqual([]);
  });
});

describe("connected with Cloudflare", () => {
  beforeEach(() => {
    answer = connection({ auth: "oauth", can_oauth: true });
  });

  it("stays open while Cloudflare is being opened", async () => {
    answer = connection({ auth: "oauth", can_oauth: true });
    const { api, user } = renderPage();
    await user.click(await screen.findByRole("button", { name: "Connect again" }));
    api.fetchMock.mockImplementationOnce(() => new Promise(() => {}));
    await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Connect with Cloudflare" }));
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  it("names the button there is when a token is refused", async () => {
    answer = connection({ can_oauth: true, state: "unauthorized" });
    renderPage();
    expect(await screen.findByText(/Connect again to change anything/)).toBeInTheDocument();
  });

  it("connects again in a dialog", async () => {
    const { user } = renderPage("", { [START]: { url: "https://dash.example.com/" } });
    await user.click(await screen.findByRole("button", { name: "Connect again" }));
    const dialog = await screen.findByRole("dialog", { name: "Connect again" });
    expect(dialog).toHaveTextContent("Use Example Account again.");
    await user.click(within(dialog).getByRole("button", { name: "Connect with Cloudflare" }));
    await waitFor(() => expect(leaveTo).toHaveBeenCalled());
  });

  it("finishes in the dialog, which then closes", async () => {
    const { api } = renderPage("?grant=g2", { [CONNECT]: connects() });
    await waitFor(() => expect(toast.success).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(api.posted(CONNECT)).toEqual([{ grant_id: "g2" }]);
  });

  it("says in the dialog what went wrong, once", async () => {
    const { user } = renderPage("?grant=g2", { [CONNECT]: new Error("You chose another Cloudflare account.") });
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("You chose another Cloudflare account.");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await user.click(screen.getByRole("button", { name: "Connect again" }));
    expect(within(await screen.findByRole("dialog")).queryByRole("alert")).not.toBeInTheDocument();
  });

  it("speaks of access, not of a token, when it is refused", async () => {
    const gone = "Cloudflare no longer accepts Winterflow's access to the account.";
    answer = connection({
      auth: "oauth",
      can_oauth: true,
      state: "unauthorized",
      error: `${gone} It may have been removed there or have expired.`,
      publications: [publication({ status: "error", error: `${gone} Connect again in Settings, Cloudflare.` })],
    });
    const { user } = renderPage();
    expect(await screen.findByText(/^Addresses that are live stay live\. Connect again/)).toBeInTheDocument();
    expect(screen.getAllByText(/no longer accepts Winterflow's access to the account/)).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByRole("alertdialog")).toHaveTextContent("To have them removed, connect again first.");
    expect(document.body).not.toHaveTextContent(/token/i);
  });

  it("without its key it says to connect again", async () => {
    answer = connection({ auth: "oauth", can_connect: false });
    renderPage();
    const key = await screen.findByText("ENCRYPTION_KEY");
    expect(key.closest("div")).toHaveTextContent(/stored access to Cloudflare.*then connect again here/);
  });
});
