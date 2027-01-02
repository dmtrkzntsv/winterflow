import { useState } from "react";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { CloudflareAddresses } from "@/components/cloudflare/cloudflare-addresses";
import { AddressRows } from "@/components/ingress-editor";
import { NotificationsContext } from "@/context/notifications-context-base";
import type { FieldErrors } from "@/lib/field-errors";
import type { PublicationState } from "@/lib/cloudflare";
import { connection, dnsRecord, notConnected, publication, publications } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { quietNotifications } from "@/test/notifications";
import type { AppEditorState, ExposedPort, IngressDomain } from "@/types/app-config";
import { connectInstance } from "@/test/instance";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));
vi.mock("@/context/use-servers", () => ({ useServers: () => ({ activeServerId: "s1" }) }));

const CF = "/api/v1/cloudflare/";
const WEB: ExposedPort = { id: "web:8080/http", container: "web", port: 8080, protocol: "http", host_port: 20013, bind: "127.0.0.1", pinned: false };
const BLOG: IngressDomain = { id: "d1", domain: "blog.example.com", expose: "web:8080", upstream_port: "", ssl: true, via: "cloudflare" };
const SHOP: IngressDomain = { id: "d2", domain: "shop.example.com", expose: "web:8080", upstream_port: "", ssl: true };

function Harness({ saved, feature, ingressOn, errors, start }: { saved: IngressDomain[]; feature: boolean; ingressOn: boolean; errors?: FieldErrors; start?: IngressDomain[] }) {
  const [state, setState] = useState<AppEditorState>({
    config: { id: "a1", name: "x", files: [], variables: [], ingress: { domains: start ?? saved, redirects: [] } },
    files: {},
    variables: {},
    storageVariables: [],
    expose: [WEB],
  });
  return (
    <CloudflareAddresses serverId="s1" appId="a1" feature={feature} ingressOn={ingressOn} saved={saved}>
      <AddressRows state={state} onChange={setState} appId="a1" serverId="s1" registrations={[]} onRefresh={() => {}} errors={errors} />
      <output data-testid="domains">{JSON.stringify(state.config.ingress?.domains)}</output>
    </CloudflareAddresses>
  );
}
const domains = () => JSON.parse(screen.getByTestId("domains").textContent ?? "[]") as IngressDomain[];
const through = () => screen.getByRole("combobox", { name: /^Reached through/ });
const THROUGH = { name: /^Reached through/ };

function setup(over: { saved?: IngressDomain[]; start?: IngressDomain[]; feature?: boolean; ingressOn?: boolean; errors?: FieldErrors; api?: Record<string, unknown> } = {}) {
  const api = fakeAPI({
    [`${CF}get-connection`]: connection(),
    [`${CF}get-publications`]: publications(),
    [`${CF}check-hostname`]: { usable: true, reason: "" },
    [`${CF}retry`]: null,
    [`${CF}publish-hostname`]: null,
    [`${CF}replace-records`]: null,
    "/api/v1/domains/check": { available: true, covered: true, registration: null, claims: null },
    ...over.api,
  });
  render(
    <MemoryRouter>
      <NotificationsContext.Provider value={quietNotifications}>
        <Harness saved={over.saved ?? []} start={over.start} feature={over.feature ?? true} ingressOn={over.ingressOn ?? true} errors={over.errors} />
      </NotificationsContext.Provider>
    </MemoryRouter>,
  );
  const reads = (name: string) => api.calls.filter((c) => c.path === CF + name);
  return { api, reads, user: userEvent.setup() };
}
const publishing = (over: Parameters<typeof publication>[0], state?: "active" | "unauthorized" | "") => ({
  [`${CF}get-publications`]: publications({ ...(state === undefined ? {} : { state, connected: state !== "" }), publications: [publication(over)] }),
});

beforeEach(() => toast.error.mockReset());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("address rows: Cloudflare Tunnel", () => {
  it("publishes a new address with a name and a domain", async () => {
    const { user } = setup({ ingressOn: false });
    await act(async () => {});
    await user.click(screen.getByRole("button", { name: "Add address" }));
    // Ingress is off and an account is connected: Cloudflare is the default.
    expect(through()).toHaveDisplayValue("Cloudflare Tunnel");
    expect(domains()[0].domain).toBe("");
    await user.type(await screen.findByRole("textbox", { name: "Name" }), "blog");
    expect(domains()).toMatchObject([{ domain: "blog.example.com", via: "cloudflare", expose: "web:8080" }]);
    expect(await screen.findByText(/https:\/\/blog\.example\.com/)).toBeInTheDocument();
  });

  it("starts on the server's ingress when that is on; switching keeps the hostname, the target and the focus", async () => {
    const { user } = setup({ saved: [SHOP] });
    const select = await screen.findByRole("combobox", THROUGH);
    expect(select).toHaveDisplayValue("This server's ingress");
    await user.selectOptions(select, "Cloudflare Tunnel");
    expect(domains()).toEqual([{ ...SHOP, via: "cloudflare" }]);
    expect(await screen.findByRole("textbox", { name: "Name" })).toHaveValue("shop");
    expect(screen.getByRole("combobox", { name: "Send to" })).toHaveValue("web:8080");
    expect(through()).toBe(select);
    await user.selectOptions(select, "This server's ingress");
    // As loaded: nothing left to save.
    expect(domains()).toEqual([SHOP]);
    expect(screen.getByLabelText("Hostname")).toHaveValue("shop.example.com");
    await user.click(screen.getByRole("button", { name: "Add address" }));
    expect(screen.getAllByRole("combobox", THROUGH)[1]).toHaveDisplayValue("This server's ingress");
  });

  it("says of an ingress address moved to Cloudflare what a DNS record of its own means", async () => {
    const { user } = setup({ saved: [SHOP] });
    await user.selectOptions(await screen.findByRole("combobox", THROUGH), "Cloudflare Tunnel");
    expect(await screen.findByText(/^If the address has a DNS record of its own/)).toHaveTextContent("it needs your OK after the save and doesn't lead to the app until then");
    // Another name has no record of this app's.
    await user.type(screen.getByRole("textbox", { name: "Name" }), "2");
    expect(await screen.findByText("People will reach the app at https://shop2.example.com")).toBeInTheDocument();
    expect(screen.queryByText(/DNS record of its own/)).not.toBeInTheDocument();
  });

  it("asks nothing and shows the rows as before on a server without the feature", async () => {
    const { api } = setup({ saved: [SHOP], feature: false });
    expect(await screen.findByLabelText("Hostname")).toHaveValue("shop.example.com");
    expect(screen.queryByRole("combobox", THROUGH)).not.toBeInTheDocument();
    await act(async () => {});
    expect(api.calls.filter((c) => c.path.startsWith(CF))).toEqual([]);
  });

  it("shows an app's addresses as before without an account, reads it once and never polls", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { reads } = setup({ saved: [SHOP], api: { [`${CF}get-connection`]: notConnected() } });
    await act(async () => void (await vi.advanceTimersByTimeAsync(200_000)));
    expect(screen.queryByRole("combobox", THROUGH)).not.toBeInTheDocument();
    expect(reads("get-connection")).toHaveLength(1);
    expect(reads("get-publications")).toHaveLength(0);
  });

  it("links to the settings instead of the fields without an account, and keeps the way back", async () => {
    const { user, reads } = setup({ api: { [`${CF}get-connection`]: notConnected() } });
    await waitFor(() => expect(reads("get-connection")).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Add address" }));
    await user.selectOptions(through(), "Cloudflare Tunnel");
    const link = await screen.findByRole("link", { name: /Connect an account/ });
    expect(link).toHaveAttribute("href", "/settings/cloudflare");
    expect(link).toHaveAttribute("target", "_blank");
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    await user.selectOptions(through(), "This server's ingress");
    expect(screen.getByLabelText("Hostname")).toBeInTheDocument();
  });

  it("reads the account again when the user comes back to the tab", async () => {
    let answer = notConnected();
    const { user, reads } = setup({ api: { [`${CF}get-connection`]: () => answer } });
    await waitFor(() => expect(reads("get-connection")).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Add address" }));
    await user.selectOptions(through(), "Cloudflare Tunnel");
    answer = connection();
    act(() => void document.dispatchEvent(new Event("visibilitychange")));
    expect(await screen.findByRole("combobox", { name: "Domain" })).toBeInTheDocument();
  });

  it("says so, with a way to try again, when the account can't be read", async () => {
    let answer: unknown = new Error("boom");
    const { user, reads } = setup({ api: { [`${CF}get-connection`]: () => answer } });
    await waitFor(() => expect(reads("get-connection")).toHaveLength(1));
    await user.click(screen.getByRole("button", { name: "Add address" }));
    await user.selectOptions(through(), "Cloudflare Tunnel");
    expect(await screen.findByText(/Couldn't read the Cloudflare domains/)).toBeInTheDocument();
    answer = connection();
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("combobox", { name: "Domain" })).toBeInTheDocument();
  });

  it("shows why the server would refuse an address, tied to its field; never asks about ingress for it", async () => {
    const reason = 'blog2.example.com is already published by the app "Shop". Remove it there first.';
    const { user, api, reads } = setup({ saved: [BLOG], api: { [`${CF}check-hostname`]: { usable: false, reason } } });
    await user.type(await screen.findByRole("textbox", { name: "Name" }), "2");
    expect(await screen.findByText(reason)).toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveAccessibleDescription(reason);
    expect(reads("check-hostname").at(-1)?.query).toBe("?server_id=s1&hostname=blog2.example.com&app_id=a1");
    expect(api.calls.filter((c) => c.path === "/api/v1/domains/check")).toEqual([]);
  });

  it("asks again when the account is read again", async () => {
    let check = { usable: false, reason: "blog2.example.com is not on a connected domain." };
    const { user } = setup({ saved: [BLOG], api: { [`${CF}check-hostname`]: () => check } });
    await user.type(await screen.findByRole("textbox", { name: "Name" }), "2");
    expect(await screen.findByText(check.reason)).toBeInTheDocument();
    check = { usable: true, reason: "" };
    act(() => void document.dispatchEvent(new Event("visibilitychange")));
    expect(await screen.findByText("People will reach the app at https://blog2.example.com")).toBeInTheDocument();
  });

  it("tells the rows' choices apart by name", async () => {
    setup({ saved: [BLOG], start: [BLOG, { ...SHOP, domain: "", id: "d9" }] });
    expect(await screen.findByRole("combobox", { name: "Reached through for blog.example.com" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Reached through for address 2" })).toBeInTheDocument();
  });

  it("an address on an unlisted domain stays, as text", async () => {
    setup({ saved: [{ ...BLOG, domain: "blog.example.net" }], api: publishing({ hostname: "blog.example.net" }) });
    await screen.findByRole("combobox", { name: "Domain" });
    expect(screen.getByRole("textbox", { name: "Hostname" })).toHaveValue("blog.example.net");
  });

  it("marks the field its message is about", async () => {
    setup({ start: [{ ...BLOG, domain: "" }], errors: { "domain:d1": "Enter a hostname." } });
    const domain = await screen.findByRole("combobox", { name: "Domain" });
    expect(domain).toHaveAttribute("aria-invalid", "true");
    expect(domain).toHaveAccessibleDescription("Choose a domain.");
    expect(screen.getByRole("textbox", { name: "Name" })).not.toHaveAttribute("aria-invalid", "true");
  });

  it("says ingress is off beside the rows that use it only", async () => {
    setup({ saved: [BLOG, SHOP], ingressOn: false });
    await screen.findByText("Live");
    expect(screen.getAllByText(/Ingress is off on this server/)).toHaveLength(1);
  });
});

describe("address rows: a published address", () => {
  const words: [PublicationState, string, RegExp | null][] = [
    ["publishing", "Publishing", /Setting up the address at Cloudflare/],
    ["connecting", "Connecting", /Waiting for the server to connect/],
    ["live", "Live", null],
    ["conflict", "Needs your OK", /already has a DNS record \(A 203\.0\.113\.7\), so it leads elsewhere/],
    ["unclaimed", "Not published", /isn't published, for example after a rollback or an edit on the server/],
    ["removing", "Removing", /taking this address down/],
    ["disconnected", "Cloudflare not connected", /tries to publish it again once an account is connected/],
    ["offline", "Server is offline", /once the server is back online/],
    ["error", "Error", /The port could not be reached/],
  ];
  it.each(words)("reads %s as %s", async (status, label, note) => {
    setup({
      saved: [BLOG],
      api: publishing({ status, conflict: status === "conflict" ? [dnsRecord()] : [], error: status === "error" ? "The port could not be reached." : "" }),
    });
    expect(await screen.findByText(label)).toBeInTheDocument();
    if (note) expect(screen.getByText(note)).toBeInTheDocument();
    const link = screen.queryByRole("link", { name: /blog\.example\.com/ });
    if (status === "live") expect(link).toHaveAttribute("href", "https://blog.example.com");
    else expect(link).not.toBeInTheDocument();
  });

  it("links to the settings while no account is connected, and stays editable", async () => {
    setup({ saved: [BLOG], api: { ...publishing({ status: "disconnected" }, ""), [`${CF}get-connection`]: notConnected() } });
    expect(await screen.findByRole("link", { name: /Open Cloudflare settings/ })).toHaveAttribute("href", "/settings/cloudflare");
    expect(screen.getByRole("textbox", { name: "Hostname" })).toHaveValue("blog.example.com");
  });

  it("asks before replacing, sends the records shown and reads again", async () => {
    const record = dnsRecord();
    const { user, api, reads } = setup({ saved: [BLOG], api: publishing({ status: "conflict", conflict: [record] }) });
    await user.click(await screen.findByRole("button", { name: "Replace record blog.example.com" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(/won't put the old record back/);
    expect(api.posted(`${CF}replace-records`)).toEqual([]);
    const before = reads("get-publications").length;
    await user.click(within(dialog).getByRole("button", { name: "Replace record" }));
    await waitFor(() => expect(api.posted(`${CF}replace-records`)).toEqual([{ server_id: "s1", hostname: "blog.example.com", records: [record] }]));
    await waitFor(() => expect(reads("get-publications").length).toBeGreaterThan(before));
  });

  it("publishes and retries", async () => {
    let status: PublicationState = "unclaimed";
    const { user, api } = setup({
      saved: [BLOG],
      api: { [`${CF}get-publications`]: () => publications({ publications: [publication({ status, error: status === "error" ? "No." : "" })] }) },
    });
    status = "error";
    await user.click(await screen.findByRole("button", { name: "Publish blog.example.com" }));
    expect(api.posted(`${CF}publish-hostname`)).toEqual([{ server_id: "s1", app_id: "a1", hostname: "blog.example.com" }]);
    await user.click(await screen.findByRole("button", { name: "Retry blog.example.com" }));
    expect(api.posted(`${CF}retry`)).toEqual([{ server_id: "s1" }]);
  });

  it("says of an address the server doesn't report that it is new, or was removed meanwhile", async () => {
    setup({ saved: [BLOG], api: { [`${CF}get-publications`]: publications({ publications: [] }) } });
    expect(await screen.findByText(/hasn't reported this address yet, or it was removed from the app meanwhile/)).toBeInTheDocument();
  });

  it("offers neither with a refused token", async () => {
    setup({ saved: [BLOG], api: publishing({ status: "error", error: "Cloudflare no longer accepts the stored API token. Replace the token in Settings, Cloudflare." }, "unauthorized") });
    expect(await screen.findByText(/no longer accepts/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Retry/ })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /Open Cloudflare settings/ })).toBeInTheDocument();
  });

  it("drops the status while the address is edited, says what happens to the old one, and shows it again", async () => {
    const { user } = setup({ saved: [BLOG] });
    await screen.findByText("Live");
    const name = screen.getByRole("textbox", { name: "Name" });
    await user.type(name, "2");
    expect(screen.queryByText("Live")).not.toBeInTheDocument();
    expect(screen.getByText("blog.example.com stops working once you save, also as a draft.")).toBeInTheDocument();
    await user.type(name, "{Backspace}");
    expect(screen.getByText("Live")).toBeInTheDocument();
    expect(screen.queryByText(/stops working/)).not.toBeInTheDocument();
  });

  it("says so for a removed address, and for one moved to ingress", async () => {
    const { user } = setup({ saved: [BLOG] });
    await screen.findByText("Live");
    await user.selectOptions(through(), "This server's ingress");
    expect(screen.getByText(/Once you save, also as a draft, blog\.example\.com no longer goes through Cloudflare Tunnel/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Remove blog.example.com" }));
    expect(screen.getByText("blog.example.com stops working once you save, also as a draft.")).toBeInTheDocument();
  });

  it.each(["conflict", "unclaimed", "removing"] as const)("doesn't claim a removed address in state %s ever worked", async (status) => {
    const { user } = setup({ saved: [BLOG], api: publishing({ status, conflict: status === "conflict" ? [dnsRecord()] : [] }) });
    await screen.findByText({ conflict: "Needs your OK", unclaimed: "Not published", removing: "Removing" }[status]);
    await user.click(screen.getByRole("button", { name: "Remove blog.example.com" }));
    expect(screen.getByText("blog.example.com is removed from this app once you save, also as a draft.")).toBeInTheDocument();
    expect(screen.queryByText(/stops working/)).not.toBeInTheDocument();
  });

  it("reads the publications once for several addresses", async () => {
    const other = { ...BLOG, id: "d3", domain: "example.org" };
    const { reads } = setup({
      saved: [BLOG, other],
      api: { [`${CF}get-publications`]: publications({ publications: [publication(), publication({ hostname: "example.org", status: "connecting" })] }) },
    });
    expect(await screen.findByText("Connecting")).toBeInTheDocument();
    expect(reads("get-publications")).toHaveLength(1);
    expect(reads("get-publications")[0].query).toBe("?server_id=s1&app_id=a1");
  });

  it("offers to read the status again when that failed", async () => {
    let answer: unknown = new Error("boom");
    const { user } = setup({ saved: [BLOG], api: { [`${CF}get-publications`]: () => answer } });
    expect(await screen.findByText(/Couldn't read this address's status/)).toBeInTheDocument();
    answer = publications();
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Live")).toBeInTheDocument();
  });

  it("stays a Cloudflare address on a server that lost the feature", async () => {
    setup({ saved: [BLOG, SHOP], feature: false, api: publishing({ status: "error", error: "The server's agent is too old to publish through Cloudflare." }) });
    expect(await screen.findByText(/too old/)).toBeInTheDocument();
    // Offered on its own row only.
    expect(screen.getAllByRole("combobox", THROUGH)).toHaveLength(1);
    expect(through()).toHaveDisplayValue("Cloudflare Tunnel");
  });
});

describe("address rows on a connected server", () => {
  const MINE: IngressDomain = { ...SHOP };
  beforeEach(() => connectInstance());

  it("shows a saved Cloudflare address, which only the cloud changes", async () => {
    const { api } = setup({ saved: [BLOG, MINE] });
    await act(async () => {});
    const row = screen.getByText("blog.example.com").closest("div.rounded-md") as HTMLElement;
    expect(row).toHaveTextContent("Cloudflare Tunnel");
    expect(row).toHaveTextContent("web:8080");
    expect(row).toHaveTextContent("Change this in Winterflow cloud.");
    for (const role of ["textbox", "combobox", "spinbutton", "button"]) expect(within(row).queryByRole(role)).not.toBeInTheDocument();
    // The other address is this server's own.
    expect(screen.getByRole("button", { name: "Remove shop.example.com" })).toBeInTheDocument();
    expect(api.calls.filter((c) => c.path.startsWith(CF))).toEqual([]);
  });

  it("offers no tunnel for a new address", async () => {
    const { api, user } = setup({ ingressOn: false });
    await user.click(screen.getByRole("button", { name: "Add address" }));
    expect(screen.getByRole("textbox", { name: "Hostname" })).toBeInTheDocument();
    expect(screen.queryByRole("combobox", THROUGH)).not.toBeInTheDocument();
    expect(domains()[0].via ?? "").toBe("");
    expect(api.calls.filter((c) => c.path.startsWith(CF))).toEqual([]);
  });
});
