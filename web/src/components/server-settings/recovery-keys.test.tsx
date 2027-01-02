import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useEffect, useState } from "react";
import { createMemoryRouter, MemoryRouter, RouterProvider } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";

import { RecoveryKeyReminder, RecoveryKeysSettings } from "@/components/server-settings/recovery-keys";
import { AuthContext, type AuthContextValue } from "@/context/auth-context-base";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import type { Server } from "@/context/servers-context-base";
import { hashRecoveryKey } from "@/lib/recovery-keys";
import { connectInstance } from "@/test/instance";
import { stubViewport } from "@/test/media";
import { fakeAgent, LOCAL_UI, recoveryKey } from "@/test/recovery-keys";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), warning: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

const SERVER = { id: "s1", name: "homelab", features: { recovery_keys: true } } as unknown as Server;
const CREATE = "/api/v1/server/create-recovery-key";
const DELETE = "/api/v1/server/delete-recovery-key";
const KEY = /^WFR(-[0-9A-HJKMNP-TV-Z]{4}){6}$/;

// show opens the page as the app does, in a data router, with /apps behind it
// for Back.
function show(
  agent: ReturnType<typeof fakeAgent>,
  over: { server?: Server; online?: boolean; auth?: Partial<AuthContextValue> } = {},
) {
  let goOffline = () => {};
  function Page() {
    const [online, setOnline] = useState(over.online ?? true);
    useEffect(() => {
      goOffline = () => setOnline(false);
    });
    return <RecoveryKeysSettings server={over.server ?? SERVER} online={online} />;
  }
  const router = createMemoryRouter(
    [
      { path: "/apps", element: <p>the apps</p> },
      { path: "/keys", element: <Page /> },
    ],
    { initialEntries: ["/apps", "/keys"], initialIndex: 1 },
  );
  const view = render(
    <AuthContext.Provider value={over.auth as AuthContextValue | undefined}>
      <agent.Provider>
        <RouterProvider router={router} />
      </agent.Provider>
    </AuthContext.Provider>,
  );
  return { ...view, goOffline: () => act(() => goOffline()), back: () => act(() => router.navigate(-1)) };
}
// reloadAsks is whether the browser would ask before a reload.
const reloadAsks = () => !window.dispatchEvent(new Event("beforeunload", { cancelable: true }));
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
    show(fakeAgent({ console: { ...LOCAL_UI, enabled: false, urls: [], fingerprint: "" } }));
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

  it("doesn't make another key when the dialog closes", async () => {
    // A closing dialog fades out, so it is still there while React shows the
    // form again. The button that was clicked must not become the form's
    // submit button: the browser acts on a click with the type the button has
    // after the handlers, which would submit the form.
    const style = document.createElement("style");
    style.textContent = '[data-state="open"]{animation-name:in} [data-state="closed"]{animation-name:out}';
    document.head.append(style);
    onTestFinished(() => style.remove());
    const user = setupUser();
    const agent = fakeAgent();
    show(agent);
    const dialog = await startKey(user);
    const saved = await within(dialog).findByRole("button", { name: "I saved it" });
    await user.click(saved);
    expect(within(dialog).getByRole("button", { name: "Create key" })).not.toBe(saved);
    expect(saved).toHaveAttribute("type", "button");
    expect(agent.posted(CREATE)).toHaveLength(1);
    // Nor does Enter in the form that fades out.
    fireEvent.submit(dialog.querySelector("form")!);
    await act(async () => {});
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
    const { goOffline } = show(fakeAgent());
    const key = (await within(await startKey(user)).findByLabelText<HTMLInputElement>("Recovery key")).value;
    goOffline();
    expect(screen.getByText(/homelab is offline/)).toBeInTheDocument();
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByLabelText("Recovery key")).toHaveValue(key);
    await user.click(within(dialog).getByRole("button", { name: "I saved it" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("asks before Back or a reload drops a key that is shown, and not once it is saved", async () => {
    const user = setupUser();
    const { back } = show(fakeAgent());
    const key = (await within(await startKey(user)).findByLabelText<HTMLInputElement>("Recovery key")).value;
    expect(reloadAsks()).toBe(true);
    await back();
    const ask = await screen.findByRole("alertdialog", { name: "Leave without saving this key?" });
    await user.click(within(ask).getByRole("button", { name: "Stay" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(screen.getByLabelText("Recovery key")).toHaveValue(key);
    await user.click(screen.getByRole("button", { name: "I saved it" }));
    expect(reloadAsks()).toBe(false);
    await back();
    expect(await screen.findByText("the apps")).toBeInTheDocument();
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  });

  it("leaves with the key when told to", async () => {
    const user = setupUser();
    const agent = fakeAgent();
    const { back } = show(agent);
    await within(await startKey(user)).findByLabelText("Recovery key");
    await back();
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Leave" }));
    expect(await screen.findByText("the apps")).toBeInTheDocument();
    // It may have been copied, so it isn't deleted.
    expect(agent.posted(DELETE)).toEqual([]);
  });

  it("asks while the key is being made; leaving deletes it once the server answered", async () => {
    const user = setupUser();
    const agent = fakeAgent();
    let answer = () => {};
    const slow = new Promise<void>((done) => (answer = done));
    const answered = agent.waitFor.getMockImplementation()!;
    const { back } = show(agent);
    await screen.findByRole("button", { name: "Add key" });
    agent.waitFor.mockImplementationOnce(async (ref: string) => (await slow, answered(ref)));
    await startKey(user);
    await waitFor(() => expect(agent.posted(CREATE)).toHaveLength(1));
    expect(reloadAsks()).toBe(true);
    await back();
    await user.click(within(await screen.findByRole("alertdialog", { name: "Leave before the key is added?" })).getByRole("button", { name: "Leave" }));
    await screen.findByText("the apps");
    expect(agent.posted(DELETE)).toEqual([]);
    answer();
    const [{ id }] = agent.posted(CREATE) as { id: string }[];
    await waitFor(() => expect(agent.posted(DELETE)).toEqual([{ server_id: "s1", id }]));
  });

  it("asks while it isn't known whether the key was added; leaving deletes it", async () => {
    const user = setupUser();
    const agent = fakeAgent({ create: () => new WaitTimeoutError() });
    const { back } = show(agent);
    await within(await startKey(user)).findByRole("alert");
    expect(reloadAsks()).toBe(true);
    await back();
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Leave" }));
    await screen.findByText("the apps");
    const [{ id }] = agent.posted(CREATE) as { id: string }[];
    await waitFor(() => expect(agent.posted(DELETE)).toEqual([{ server_id: "s1", id }]));
  });

  it("keeps a key that may have been added when sending it again is refused", async () => {
    const user = setupUser();
    let tries = 0;
    const busy = { status: 1, error: "The recovery keys are in use. Try again in a moment." };
    const agent = fakeAgent({ create: () => [new WaitTimeoutError(), busy, {}][tries++] });
    show(agent);
    const dialog = await startKey(user);
    await user.click(await within(dialog).findByRole("button", { name: "Try again" }));
    await waitFor(() => expect(within(dialog).getByRole("alert")).toHaveTextContent(busy.error));
    await user.click(within(dialog).getByRole("button", { name: "Try again" }));
    await within(dialog).findByLabelText("Recovery key");
    const [first, second, third] = agent.posted(CREATE);
    expect(second).toEqual(first);
    expect(third).toEqual(first);
  });

  it("says that a key nobody has may be left when it couldn't be deleted after Cancel", async () => {
    const user = setupUser();
    const agent = fakeAgent({ create: () => new WaitTimeoutError(), remove: () => new WaitTimeoutError() });
    show(agent);
    const dialog = await startKey(user);
    await within(dialog).findByRole("alert");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(toast.warning).toHaveBeenCalledWith("A recovery key nobody has may be left on homelab", {
        description: "It would be in the list as Safe. If it is, delete it there.",
        duration: Infinity,
        closeButton: true,
      }),
    );
  });

  it("takes away the count of keys left once there is another key", async () => {
    const user = setupUser();
    const dismissKeysLeft = vi.fn();
    show(fakeAgent(), { auth: { dismissKeysLeft } });
    await screen.findByRole("button", { name: "Add key" });
    expect(dismissKeysLeft).not.toHaveBeenCalled();
    await within(await startKey(user)).findByLabelText("Recovery key");
    expect(dismissKeysLeft).toHaveBeenCalled();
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

  it.each([
    ["the server's command", LOCAL_UI.command, LOCAL_UI.command],
    ["both programs for an older agent", "", "sudo winterflow recovery-key or sudo winterflow-agent recovery-key"],
  ])("over plain HTTP it says why no key can be made, with %s", async (_name, command, shown) => {
    vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) });
    show(fakeAgent({ keys: { s1: [recoveryKey()] }, console: { ...LOCAL_UI, command } }));
    await rows();
    expect(screen.queryByRole("button", { name: "Add key" })).not.toBeInTheDocument();
    expect(screen.getByText(/This page is open over plain HTTP/)).toHaveTextContent(
      `This page is open over plain HTTP, where the browser can't make a key. Open it over HTTPS, or run ${shown} on the server.`,
    );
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
      [{ console: { ...LOCAL_UI, enabled: false, urls: [], fingerprint: "" } }, SERVER, true],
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
