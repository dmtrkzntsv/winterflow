import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RecoveryKeyReminder, RecoveryKeysSettings } from "@/components/server-settings/recovery-keys";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import type { Server } from "@/context/servers-context-base";
import { hashRecoveryKey } from "@/lib/recovery-keys";
import { connectInstance } from "@/test/instance";
import { stubViewport } from "@/test/media";
import { fakeAgent, LOCAL_UI, recoveryKey } from "@/test/recovery-keys";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

const SERVER = { id: "s1", name: "homelab", features: { recovery_keys: true } } as unknown as Server;
const CREATE = "/api/v1/server/create-recovery-key";
const KEY = /^WFR(-[0-9A-HJKMNP-TV-Z]{4}){6}$/;

function show(agent: ReturnType<typeof fakeAgent>, over: { server?: Server; online?: boolean } = {}) {
  return render(
    <MemoryRouter>
      <agent.Provider>
        <RecoveryKeysSettings server={over.server ?? SERVER} online={over.online ?? true} />
      </agent.Provider>
    </MemoryRouter>,
  );
}
const setupUser = () => userEvent.setup({ delay: null });
const rows = async () => within(await screen.findByRole("list", { name: "Recovery keys" })).getAllByRole("listitem");
const startKey = async (user: ReturnType<typeof setupUser>, label = "Safe") => {
  await user.click(await screen.findByRole("button", { name: "Add key" }));
  const dialog = await screen.findByRole("dialog");
  await user.type(within(dialog).getByLabelText("Label"), label);
  await user.click(within(dialog).getByRole("button", { name: "Create key" }));
  return dialog;
};

beforeEach(() => {
  for (const f of Object.values(toast)) f.mockReset();
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("RecoveryKeysSettings", () => {
  it("lists the keys with who made them and whether they still sign in, and where to use them", async () => {
    show(
      fakeAgent({
        keys: {
          s1: [
            recoveryKey(),
            recoveryKey({ id: "k2", label: "", made_by: "cli", used_at: "2026-12-30T12:00:00Z", still_opens: false }),
            recoveryKey({ id: "k3", label: "Last", used_at: "2026-12-30T12:00:00Z" }),
          ],
        },
      }),
    );
    const [safe, cli, last] = await rows();
    expect(safe).toHaveTextContent("Safe");
    expect(safe).toHaveTextContent("Made by ann@example.test");
    expect(safe).toHaveTextContent("Not used");
    expect(cli).toHaveTextContent("No label");
    expect(cli).toHaveTextContent("Made on the server");
    expect(cli).toHaveTextContent("Used, browsers signed in with it stay signed in");
    expect(last).toHaveTextContent("Used, still signs in until there is another key");
    expect(screen.getByRole("link", { name: "https://192.0.2.7:7443" })).toHaveAttribute("href", "https://192.0.2.7:7443");
    expect(screen.getByText("AB:CD:EF:01")).toBeInTheDocument();
    expect(screen.queryByText(/has no recovery key/)).not.toBeInTheDocument();
  });

  it("reminds of a key while none signs in, and offers one", async () => {
    show(fakeAgent({ keys: { s1: [recoveryKey({ used_at: "2026-12-30T12:00:00Z", still_opens: false })] } }));
    expect(await screen.findByText(/This server has no recovery key that signs in\./)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add key" })).toBeEnabled();
  });

  it("says when the local UI is off", async () => {
    show(fakeAgent({ console: { enabled: false, urls: [], fingerprint: "" } }));
    expect(await screen.findByText(/The local UI is off on this server/)).toHaveTextContent("WEB_PORT=0");
    expect(screen.queryByText(/has no recovery key that signs in/)).not.toBeInTheDocument();
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
  });

  it("shows a new key once, sends only its hash, and closes only after I saved it", async () => {
    const user = setupUser();
    const store = vi.spyOn(Storage.prototype, "setItem");
    const logged = (["log", "info", "warn", "error", "debug"] as const).map((m) => vi.spyOn(console, m).mockImplementation(() => {}));
    const agent = fakeAgent();
    show(agent);
    const dialog = await startKey(user, " Safe ");
    const field = await within(dialog).findByLabelText<HTMLInputElement>("Recovery key");
    const key = field.value;
    expect(key).toMatch(KEY);
    expect(agent.posted(CREATE)).toEqual([{ server_id: "s1", id: expect.any(String), label: "Safe", hash: await hashRecoveryKey(key) }]);
    // The key itself goes nowhere.
    expect(JSON.stringify(agent.fetchMock.mock.calls)).not.toContain(key);
    expect(JSON.stringify(store.mock.calls)).not.toContain(key);
    expect(JSON.stringify(logged.map((l) => l.mock.calls))).not.toContain(key);
    expect(window.location.href).not.toContain(key);
    // What to use it with is beside it.
    expect(within(dialog).getByText("https://192.0.2.7:7443")).toBeInTheDocument();
    expect(within(dialog).getByText("AB:CD:EF:01")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Copy recovery key" })).toBeInTheDocument();
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    // The styles hide the close button, which jsdom doesn't see; it does nothing either.
    await user.click(within(dialog).getByRole("button", { name: "Close" }));
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "I saved it" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(document.body).not.toHaveTextContent(key);
    // The list was read again, and the create never resent.
    expect(agent.calls.filter((c) => c.path.endsWith("get-recovery-keys"))).toHaveLength(2);
    expect(agent.posted(CREATE)).toHaveLength(1);
  });

  it("downloads the key with the address and the fingerprint", async () => {
    const user = setupUser();
    const blobs: Blob[] = [];
    vi.stubGlobal("URL", Object.assign(URL, { createObjectURL: (b: Blob) => (blobs.push(b), "blob:x"), revokeObjectURL: vi.fn() }));
    const clicked = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    show(fakeAgent());
    const dialog = await startKey(user);
    const key = (await within(dialog).findByLabelText<HTMLInputElement>("Recovery key")).value;
    await user.click(within(dialog).getByRole("button", { name: "Download" }));
    expect(clicked).toHaveBeenCalledTimes(1);
    const text = await new Promise<string>((done) => {
      const r = new FileReader();
      r.onload = () => done(String(r.result));
      r.readAsText(blobs[0]);
    });
    for (const part of [key, "homelab", LOCAL_UI.urls[0], LOCAL_UI.fingerprint]) expect(text).toContain(part);
  });

  it("on a phone the key's sheet can't be dismissed either", async () => {
    stubViewport(390);
    const user = setupUser();
    show(fakeAgent());
    const dialog = await startKey(user);
    await within(dialog).findByLabelText("Recovery key");
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "I saved it" })).toBeInTheDocument();
  });

  it("sends a create of unknown outcome again with the same id and hash, and shows the key only then", async () => {
    const user = setupUser();
    let tries = 0;
    const agent = fakeAgent({ create: () => (++tries === 1 ? new WaitTimeoutError() : {}) });
    show(agent);
    const dialog = await startKey(user);
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("The server didn't answer, so the key may have been added. Try again with the same key.");
    expect(within(dialog).queryByLabelText("Recovery key")).not.toBeInTheDocument();
    expect(within(dialog).getByLabelText("Label")).toBeDisabled();
    await user.click(within(dialog).getByRole("button", { name: "Try again" }));
    await within(dialog).findByLabelText("Recovery key");
    const [first, second] = agent.posted(CREATE);
    expect(second).toEqual(first);
  });

  it("keeps an unsaved key on screen when the server goes offline", async () => {
    const user = setupUser();
    const agent = fakeAgent();
    const page = (online: boolean) => (
      <MemoryRouter>
        <agent.Provider>
          <RecoveryKeysSettings server={SERVER} online={online} />
        </agent.Provider>
      </MemoryRouter>
    );
    const { rerender } = render(page(true));
    const key = (await within(await startKey(user)).findByLabelText<HTMLInputElement>("Recovery key")).value;
    rerender(page(false));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByLabelText("Recovery key")).toHaveValue(key);
    await user.click(within(dialog).getByRole("button", { name: "I saved it" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  // Nobody has seen that key, so nobody could use it.
  it("deletes a key that may have been added when it is given up", async () => {
    const user = setupUser();
    const agent = fakeAgent({ create: () => new WaitTimeoutError() });
    show(agent);
    const dialog = await startKey(user);
    await within(dialog).findByRole("alert");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    const [{ id }] = agent.posted(CREATE) as { id: string }[];
    await waitFor(() => expect(agent.posted("/api/v1/server/delete-recovery-key")).toEqual([{ server_id: "s1", id }]));
    await waitFor(() => expect(agent.calls.filter((c) => c.path.endsWith("get-recovery-keys"))).toHaveLength(2));
  });

  it("a refused create says why and adds nothing; the next one is a new key", async () => {
    const user = setupUser();
    let tries = 0;
    const agent = fakeAgent({
      create: () => (++tries === 1 ? { status: 1, error: "This server already has 20 unused recovery keys. Delete one first." } : {}),
    });
    show(agent);
    const dialog = await startKey(user);
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("This server already has 20 unused recovery keys. Delete one first.");
    await user.click(within(dialog).getByRole("button", { name: "Create key" }));
    await within(dialog).findByLabelText("Recovery key");
    const [first, second] = agent.posted(CREATE) as { id: string; hash: string }[];
    expect(second.hash).not.toBe(first.hash);
    expect(second.id).not.toBe(first.id);
  });

  it("deletes a key after a confirmation", async () => {
    const user = setupUser();
    const agent = fakeAgent({ keys: { s1: [recoveryKey()] } });
    show(agent);
    await user.click(await screen.findByRole("button", { name: "Actions for Safe" }));
    await user.click(await screen.findByRole("menuitem", { name: "Delete" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("It no longer signs in, and every browser signed in with it is signed out.");
    await user.click(within(dialog).getByRole("button", { name: "Delete key" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(agent.posted("/api/v1/server/delete-recovery-key")).toEqual([{ server_id: "s1", id: "k1" }]);
  });

  it("over plain HTTP it says why no key can be made", async () => {
    vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) });
    show(fakeAgent({ keys: { s1: [recoveryKey()] } }));
    await rows();
    expect(screen.queryByRole("button", { name: "Add key" })).not.toBeInTheDocument();
    expect(
      screen.getByText("This page is open over plain HTTP, where the browser can't make a key. Open it over HTTPS, or run sudo winterflow recovery-key on the server."),
    ).toBeInTheDocument();
  });

  it("asks an offline server and an older agent nothing", async () => {
    const agent = fakeAgent();
    const { unmount } = show(agent, { online: false });
    expect(screen.getByText("homelab is offline. Its recovery keys can be read and changed once it is back.")).toBeInTheDocument();
    unmount();
    show(agent, { server: { ...SERVER, features: {} } });
    expect(screen.getByText("Update the server's agent to use recovery keys.")).toBeInTheDocument();
    expect(agent.calls).toEqual([]);
  });

  it("offers to read again after a failure", async () => {
    show(fakeAgent({ keys: { s1: new WaitTimeoutError() } }));
    expect(await screen.findByText("Couldn't read the recovery keys.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Add key" })).not.toBeInTheDocument();
  });

  it("works the same on the server's own UI", async () => {
    connectInstance();
    show(fakeAgent({ keys: { s1: [recoveryKey()] } }));
    expect(await rows()).toHaveLength(1);
  });
});

describe("RecoveryKeyReminder", () => {
  const remind = (agent: ReturnType<typeof fakeAgent>, server = SERVER, online = true) =>
    render(
      <MemoryRouter>
        <agent.Provider>
          <RecoveryKeyReminder server={server} online={online} />
        </agent.Provider>
      </MemoryRouter>,
    );

  it("leads to the keys page while no key signs in", async () => {
    remind(fakeAgent());
    expect(await screen.findByText(/This server has no recovery key that signs in\./)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Add a recovery key" })).toHaveAttribute("href", "/server/s1/settings/recovery-keys");
  });

  it("is silent with a key, without the local UI, and when it can't ask", async () => {
    const cases: [Parameters<typeof fakeAgent>[0], Server, boolean][] = [
      [{ keys: { s1: [recoveryKey()] } }, SERVER, true],
      [{ console: { enabled: false, urls: [], fingerprint: "" } }, SERVER, true],
      [{ keys: { s1: new WaitTimeoutError() } }, SERVER, true],
      [{}, SERVER, false],
      [{}, { ...SERVER, features: {} }, true],
    ];
    for (const [opts, server, online] of cases) {
      const agent = fakeAgent(opts);
      const { container, unmount } = remind(agent, server, online);
      if (online && server === SERVER) await waitFor(() => expect(agent.calls).toHaveLength(1));
      await new Promise((r) => setTimeout(r, 0));
      expect(container).toBeEmptyDOMElement();
      unmount();
    }
  });
});
