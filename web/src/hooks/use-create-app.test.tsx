import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useParams } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { AppsContext, SaveFailedError, type App, type AppsContextValue } from "@/context/apps-context-base";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { COMPOSE_CREATE_WAIT_MS, GIT_CREATE_WAIT_MS, useCreateApp } from "@/hooks/use-create-app";
import { emptyEditorState, newGitSource } from "@/lib/app-editor-io";
import {
  HELD_CREATE_CAP_MS,
  claimCreate,
  onCreateExpiry,
  onUnattendedCreate,
  pendingCreates,
  releaseCreate,
  resetHeldCreates,
  settleLateCreate,
} from "@/lib/held-creates";
import type { AppEditorState } from "@/types/app-config";

// The form picks the new app's id: "n1" unless a test says otherwise.
const newUUID = vi.hoisted(() => vi.fn());
vi.mock("@/lib/uuid", () => ({ newUUID }));
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

// timeout is a create the agent didn't answer in time, with its request id.
const timeout = (ref = "r1") => {
  const e = new WaitTimeoutError();
  e.ref = ref;
  return e;
};

const app = (id: string, name: string) => ({ id, name, serverId: "s1", version: "1", icon: "", color: "", createdAt: "" }) as App;

const named = (name: string, git = false): AppEditorState => {
  const s = emptyEditorState();
  return { ...s, config: { ...s.config, name, ...(git ? { source: { ...newGitSource(), repo_url: "https://x/y" } } : {}) } };
};

function Creator({ start, holding = "" }: { start: AppEditorState; holding?: string }) {
  const { create, busy, error, stillCreating, waiting } = useCreateApp("s1", holding);
  return (
    <>
      <button onClick={() => void create(start)}>create</button>
      <p>busy {String(busy)}</p>
      <p>still {stillCreating || "-"}</p>
      <p>error {error || "-"}</p>
      <p>waiting {String(waiting)}</p>
    </>
  );
}

function Landing() {
  return <p>app {useParams().appId}</p>;
}

type SaveApp = AppsContextValue["saveApp"];

function setup(saveApp: SaveApp, start = named("shop"), holding = "") {
  const reconcile = vi.fn(async () => [] as App[]);
  const noteDeployFailure = vi.fn();
  const value = (apps: App[]) => ({ apps, saveApp, getPublicKey: async () => "K", reconcile, noteDeployFailure }) as unknown as AppsContextValue;
  const tree = (apps: App[], show = true, holds = start.config.name) => (
    <MemoryRouter initialEntries={["/server/s1/new"]}>
      <AppsContext.Provider value={value(apps)}>
        <Routes>
          <Route path="/server/s1/new" element={show ? <Creator start={{ ...start, config: { ...start.config, name: holds } }} holding={holding && holds} /> : <p>left</p>} />
          <Route path="/server/s1/app/:appId" element={<Landing />} />
          <Route path="/server/s1" element={<p>apps</p>} />
        </Routes>
      </AppsContext.Provider>
    </MemoryRouter>
  );
  const view = render(tree([app("old", "blog")]));
  return { ...view, tree, reconcile, noteDeployFailure };
}

describe("useCreateApp", () => {
  beforeEach(() => {
    resetHeldCreates();
    newUUID.mockReset().mockReturnValue("n1");
    toast.success.mockReset();
    toast.error.mockReset();
    toast.info.mockReset();
  });

  it("waits 5 minutes for a compose app and 9.5 for a Git one (below the API's 10-minute pending limit)", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => [app("n1", "shop")]);
    const first = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("app n1");
    expect(saveApp.mock.calls[0][1]).toEqual({ timeoutMs: COMPOSE_CREATE_WAIT_MS });
    first.unmount();

    const git = vi.fn<SaveApp>(async () => [app("n1", "repo")]);
    setup(git, named("repo", true));
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("app n1");
    expect(git.mock.calls[0][1]).toEqual({ timeoutMs: GIT_CREATE_WAIT_MS });
    expect(COMPOSE_CREATE_WAIT_MS).toBe(300_000);
    expect(GIT_CREATE_WAIT_MS).toBe(570_000);
  });

  it("keeps a create of an unknown request claimed until the app appears, then opens it", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("")));
    const { rerender, tree, reconcile } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(await screen.findByText("still shop")).toBeInTheDocument();
    expect(screen.getByText("error -")).toBeInTheDocument();
    expect(screen.getByText("busy false")).toBeInTheDocument();
    // Its list may not be read (a standalone agent is still busy with it).
    expect(reconcile).not.toHaveBeenCalled();

    // A second Create of the same name sends nothing.
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(saveApp).toHaveBeenCalledTimes(1);

    // Another app of that name (already listed before) is not it.
    rerender(tree([app("old", "blog"), app("other", "blog")]));
    expect(screen.getByText("still shop")).toBeInTheDocument();
    rerender(tree([app("old", "blog"), app("n1", "shop")]));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
  });

  // The agent lists a new app at its commit, before its first deploy ends.
  describe("a slow create listed while it still deploys", () => {
    const listed = [app("old", "blog"), app("n1", "shop")];

    async function deploying(holding = "") {
      const user = userEvent.setup();
      const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r1")));
      const view = setup(saveApp, named("shop"), holding);
      await user.click(screen.getByRole("button", { name: "create" }));
      await screen.findByText("still shop");
      view.rerender(view.tree(listed));
      return { ...view, user, saveApp };
    }

    it("still reads as creating, and can't be sent again", async () => {
      const { user, saveApp } = await deploying();
      expect(screen.getByText("still shop")).toBeInTheDocument();
      expect(screen.getByText("waiting true")).toBeInTheDocument();
      expect(toast.success).not.toHaveBeenCalled();
      await user.click(screen.getByRole("button", { name: "create" }));
      expect(saveApp).toHaveBeenCalledTimes(1);
    });

    it("sends nothing under another name either", async () => {
      const { user, saveApp, rerender, tree } = await deploying("shop");
      newUUID.mockReturnValue("n2");
      rerender(tree(listed, true, "store"));
      await user.click(screen.getByRole("button", { name: "create" }));
      expect(saveApp).toHaveBeenCalledTimes(1);
      expect(screen.getByText("waiting true")).toBeInTheDocument();
    });

    it("opens with its failure noted when the deploy then fails", async () => {
      const { reconcile, noteDeployFailure } = await deploying();
      reconcile.mockResolvedValueOnce(listed);
      await act(async () => settleLateCreate("r1", { failed: true, error: "port is already allocated" }));
      expect(await screen.findByText("app n1")).toBeInTheDocument();
      expect(noteDeployFailure).toHaveBeenCalledWith("n1", "port is already allocated");
      expect(toast.error).toHaveBeenCalledTimes(1);
      expect(toast.success).not.toHaveBeenCalled();
    });

    it("notes the failure on the listed app when the agent's list can't be read", async () => {
      const { reconcile, noteDeployFailure } = await deploying();
      reconcile.mockRejectedValueOnce(new Error("agent busy"));
      await act(async () => settleLateCreate("r1", { failed: true, error: "port is already allocated" }));
      expect(await screen.findByText("app n1")).toBeInTheDocument();
      expect(noteDeployFailure).toHaveBeenCalledWith("n1", "port is already allocated");
    });

    it("opens, told once, when the deploy then goes through", async () => {
      await deploying();
      act(() => settleLateCreate("r1", { failed: false, error: "", list: listed }));
      expect(await screen.findByText("app n1")).toBeInTheDocument();
      expect(toast.success).toHaveBeenCalledTimes(1);
      expect(pendingCreates()).toEqual([]);
    });

    it.each([
      { end: "a failure", outcome: { failed: true, error: "port is already allocated" } },
      { end: "a success", outcome: { failed: false, error: "", list: listed } },
    ])("hands $end to the shell, once, when the form was closed", async ({ outcome }) => {
      const { rerender, tree } = await deploying();
      const unattended = vi.fn();
      onUnattendedCreate(unattended);
      rerender(tree(listed, false));
      act(() => settleLateCreate("r1", outcome));
      expect(unattended).toHaveBeenCalledTimes(1);
      expect(unattended).toHaveBeenCalledWith(expect.objectContaining({ name: "shop" }), outcome);
      expect(toast.success).not.toHaveBeenCalled();
      expect(pendingCreates()).toEqual([]);
    });
  });

  it("opens the listed app at the cap when its result was missed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r1")));
      const { rerender, tree } = setup(saveApp);
      onCreateExpiry(async () => {});
      act(() => screen.getByRole("button", { name: "create" }).click());
      await screen.findByText("still shop");
      rerender(tree([app("n1", "shop")]));
      act(() => vi.advanceTimersByTime(HELD_CREATE_CAP_MS - 1000));
      expect(screen.getByText("still shop")).toBeInTheDocument();
      await act(async () => vi.advanceTimersByTime(1000));
      expect(await screen.findByText("app n1")).toBeInTheDocument();
      expect(toast.success).toHaveBeenCalledTimes(1);
      expect(pendingCreates()).toEqual([]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("sends one id for the new app as long as the form is open, and names every earlier try", async () => {
    let n = 0;
    newUUID.mockImplementation(() => `id-${++n}`);
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(new Error("the name is taken")));
    setup(saveApp);
    for (let i = 1; i <= 3; i++) {
      await user.click(screen.getByRole("button", { name: "create" }));
      await vi.waitFor(() => expect(saveApp).toHaveBeenCalledTimes(i));
      await screen.findByText("busy false");
    }
    const sent = saveApp.mock.calls.map(([b]) => b);
    expect(new Set(sent.map((b) => b.new_app_id)).size).toBe(1);
    expect(sent[0].new_app_id).toMatch(/^id-/);
    expect(new Set(sent.map((b) => b.save_id)).size).toBe(3);
    expect(sent.map((b) => b.after)).toEqual([[], [sent[0].save_id], [sent[0].save_id, sent[1].save_id]]);
    for (const b of sent) {
      expect(b).not.toHaveProperty("base");
      expect(b.app).not.toHaveProperty("id");
    }
  });

  it("gives another form another id", async () => {
    let n = 0;
    newUUID.mockImplementation(() => `id-${++n}`);
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(new Error("the name is taken")));
    const first = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("error the name is taken");
    first.unmount();
    setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("error the name is taken");
    const [a, b] = saveApp.mock.calls.map(([body]) => body);
    expect(b.new_app_id).not.toBe(a.new_app_id);
    expect(b.after).toEqual([]);
  });

  it("makes one app when a create went through, its answer and the list were lost, and the form is corrected and sent again", async () => {
    newUUID.mockImplementation(() => "n" + String(newUUID.mock.calls.length));
    const user = userEvent.setup();
    // What the agent holds, by the id each save names: a second app would show.
    const stored = new Map<string, App>();
    let lost = true;
    const saveApp = vi.fn<SaveApp>(async (body) => {
      const id = String(body.new_app_id ?? `other-${stored.size}`);
      stored.set(id, app(id, String(body.app.name)));
      if (lost) throw new SaveFailedError("the connection to the agent was lost");
      return [...stored.values()];
    });
    const value = {
      apps: [],
      saveApp,
      getPublicKey: async () => "K",
      reconcile: vi.fn(async () => Promise.reject(new Error("agent offline"))),
      noteDeployFailure: vi.fn(),
    } as unknown as AppsContextValue;
    const tree = (name: string) => (
      <MemoryRouter initialEntries={["/server/s1/new"]}>
        <AppsContext.Provider value={value}>
          <Routes>
            <Route path="/server/s1/new" element={<Creator start={named(name)} holding={name} />} />
            <Route path="/server/s1/app/:appId" element={<Landing />} />
          </Routes>
        </AppsContext.Provider>
      </MemoryRouter>
    );
    const { rerender } = render(tree("shop"));
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("error the connection to the agent was lost");
    lost = false;
    rerender(tree("store"));
    await user.click(screen.getByRole("button", { name: "create" }));
    const [only, ...others] = [...stored.values()];
    expect(others).toEqual([]);
    expect(only.name).toBe("store");
    // Found by its id, though the form had sent it before.
    expect(await screen.findByText(`app ${only.id}`)).toBeInTheDocument();
  });

  it("opens an app that was already created, without calling it failed", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(new SaveFailedError("This app was already created. Open it to change it.")));
    const { reconcile, noteDeployFailure } = setup(saveApp);
    reconcile.mockResolvedValueOnce([app("n1", "shop")]);
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
    expect(toast.info).toHaveBeenCalledWith("This app was already created");
    expect(toast.error).not.toHaveBeenCalled();
    expect(noteDeployFailure).not.toHaveBeenCalled();
  });

  it("sends nothing else while its own slow create runs, and gives the next app its own id once that one landed", async () => {
    let n = 0;
    newUUID.mockImplementation(() => `id-${++n}`);
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r1")));
    const view = setup(saveApp, named("shop"), "shop");
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    const id = saveApp.mock.calls[0][0].new_app_id!;
    // The form now holds another name: sending it would change shop.
    view.rerender(view.tree([], true, "blog"));
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(saveApp).toHaveBeenCalledTimes(1);
    expect(screen.getByText("waiting true")).toBeInTheDocument();
    act(() => settleLateCreate("r1", { failed: false, error: "", list: [app(id, "shop")] }));
    expect(toast.success).toHaveBeenCalledWith("shop is ready", expect.anything());
    expect(screen.getByText("waiting false")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "create" }));
    await vi.waitFor(() => expect(saveApp).toHaveBeenCalledTimes(2));
    const second = saveApp.mock.calls[1][0];
    expect(second.new_app_id).not.toBe(id);
    expect(second.after).toEqual([]);
  });

  it("gives the next app its own id when only the list tells that the slow one landed", async () => {
    let n = 0;
    newUUID.mockImplementation(() => `id-${++n}`);
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r1")));
    const view = setup(saveApp, named("shop"), "shop");
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    const id = saveApp.mock.calls[0][0].new_app_id!;
    // Its name is freed (the cap passed) before the list shows it.
    act(() => void releaseCreate(pendingCreates()[0].slot));
    view.rerender(view.tree([app(id, "shop")], true, "blog"));
    await user.click(screen.getByRole("button", { name: "create" }));
    await vi.waitFor(() => expect(saveApp).toHaveBeenCalledTimes(2));
    expect(saveApp.mock.calls[1][0].new_app_id).not.toBe(id);
  });

  it("gives the next app its own id, too, once a late failure left the first one", async () => {
    let n = 0;
    newUUID.mockImplementation(() => `id-${++n}`);
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r1")));
    const view = setup(saveApp, named("shop"), "shop");
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    const id = saveApp.mock.calls[0][0].new_app_id!;
    view.rerender(view.tree([], true, "blog"));
    view.reconcile.mockResolvedValueOnce([app(id, "shop")]);
    await act(async () => settleLateCreate("r1", { failed: true, error: "port is already allocated" }));
    expect(toast.error).toHaveBeenCalledWith("shop couldn't start", expect.anything());
    await user.click(screen.getByRole("button", { name: "create" }));
    await vi.waitFor(() => expect(saveApp).toHaveBeenCalledTimes(2));
    expect(saveApp.mock.calls[1][0].new_app_id).not.toBe(id);
  });

  it("keeps the name claimed after the form is left, and the reopened form opens the app when the late result comes", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r7")));
    const { rerender, tree } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    rerender(tree([], false));
    expect(screen.getByText("left")).toBeInTheDocument();
    // Opened again: it still says so, and Create sends nothing.
    rerender(tree([]));
    expect(screen.getByText("still shop")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(saveApp).toHaveBeenCalledTimes(1);
    // Another command's result is not it.
    act(() => settleLateCreate("other", { failed: false, error: "" }));
    expect(pendingCreates()).toHaveLength(1);
    act(() => settleLateCreate("r7", { failed: false, error: "", list: [app("old", "blog"), app("n1", "shop")] }));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
    expect(toast.success).toHaveBeenCalledWith("App created");
    expect(pendingCreates()).toHaveLength(0);
  });

  it("explains a late failure on the reopened form, and frees Create", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r8")));
    const { rerender, tree } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    rerender(tree([], false));
    rerender(tree([]));
    act(() => settleLateCreate("r8", { failed: true, error: "pull access denied" }));
    expect(await screen.findByText("error pull access denied")).toBeInTheDocument();
    expect(screen.getByText("still -")).toBeInTheDocument();
  });

  it("only toasts a late success on a form that holds another app's name now", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r9")));
    const view = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    view.unmount();
    setup(saveApp, named("blog"), "blog");
    act(() => settleLateCreate("r9", { failed: false, error: "", list: [app("n1", "shop")] }));
    expect(toast.success).toHaveBeenCalledWith("shop is ready", expect.objectContaining({ action: expect.objectContaining({ label: "Open" }) }));
    expect(screen.getByRole("button", { name: "create" })).toBeInTheDocument();
  });

  it("shows a create still in its first wait as still creating on a reopened form, which opens the app when it lands", async () => {
    const user = userEvent.setup();
    let answer: (list: App[]) => void = () => {};
    const saveApp = vi.fn<SaveApp>(() => new Promise<App[]>((resolve) => (answer = resolve)));
    const { rerender, tree } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(await screen.findByText("busy true")).toBeInTheDocument();
    // The form that sent it says busy, not still creating.
    expect(screen.getByText("still -")).toBeInTheDocument();
    rerender(tree([], false));
    rerender(tree([]));
    expect(screen.getByText("still shop")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(saveApp).toHaveBeenCalledTimes(1);
    await act(async () => answer([app("old", "blog"), app("n1", "shop")]));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
    expect(pendingCreates()).toHaveLength(0);
  });

  it("doesn't open anything from a form that was left: the outcome goes to the shell", async () => {
    const user = userEvent.setup();
    let fail: (e: Error) => void = () => {};
    const saveApp = vi.fn<SaveApp>(() => new Promise<App[]>((_, reject) => (fail = reject)));
    const unattended = vi.fn();
    const { rerender, tree, reconcile } = setup(saveApp);
    onUnattendedCreate(unattended);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("busy true");
    rerender(tree([], false));
    await act(async () => fail(new Error("refused: bad compose file")));
    expect(screen.getByText("left")).toBeInTheDocument();
    expect(unattended).toHaveBeenCalledWith(expect.objectContaining({ name: "shop" }), {
      failed: true,
      error: "refused: bad compose file",
      left: null,
    });
    expect(reconcile).not.toHaveBeenCalled();
  });

  it("hands a success that lands after the form was left to the shell", async () => {
    const user = userEvent.setup();
    let answer: (list: App[]) => void = () => {};
    const saveApp = vi.fn<SaveApp>(() => new Promise<App[]>((resolve) => (answer = resolve)));
    const unattended = vi.fn();
    const { rerender, tree } = setup(saveApp);
    onUnattendedCreate(unattended);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("busy true");
    rerender(tree([], false));
    await act(async () => answer([app("n1", "shop")]));
    expect(screen.getByText("left")).toBeInTheDocument();
    expect(unattended).toHaveBeenCalledWith(expect.objectContaining({ name: "shop" }), { failed: false, error: "", list: [app("n1", "shop")] });
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("doesn't open the app a late failure left when the form is left while the list is read", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r6")));
    const unattended = vi.fn();
    const { rerender, tree, reconcile, noteDeployFailure } = setup(saveApp);
    onUnattendedCreate(unattended);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    let listed: (list: App[]) => void = () => {};
    reconcile.mockImplementationOnce(() => new Promise<App[]>((resolve) => (listed = resolve)));
    act(() => settleLateCreate("r6", { failed: true, error: "port is already allocated" }));
    rerender(tree([], false));
    await act(async () => listed([app("old", "blog"), app("n1", "shop")]));
    expect(screen.getByText("left")).toBeInTheDocument();
    expect(noteDeployFailure).toHaveBeenCalledWith("n1", "port is already allocated");
    expect(unattended).toHaveBeenCalledWith(expect.objectContaining({ name: "shop" }), {
      failed: true,
      error: "port is already allocated",
      left: app("n1", "shop"),
    });
    expect(reconcile).toHaveBeenCalledTimes(1);
  });

  it("refuses a name another tab is creating", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => [app("n1", "shop")]);
    setup(saveApp);
    act(() => void claimCreate("s1", "shop", "n1"));
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(saveApp).not.toHaveBeenCalled();
    expect(screen.getByText("still shop")).toBeInTheDocument();
  });

  it("gives the name back after the cap when no result ever comes", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout()));
      setup(saveApp);
      act(() => screen.getByRole("button", { name: "create" }).click());
      await screen.findByText("still shop");
      act(() => vi.advanceTimersByTime(HELD_CREATE_CAP_MS - 1000));
      expect(screen.getByText("still shop")).toBeInTheDocument();
      // The agent's list is read once before the name is freed.
      let listed: () => void = () => {};
      const reconcile = vi.fn(() => new Promise<void>((resolve) => (listed = resolve)));
      onCreateExpiry(reconcile);
      act(() => vi.advanceTimersByTime(1000));
      expect(reconcile).toHaveBeenCalledTimes(1);
      expect(screen.getByText("still shop")).toBeInTheDocument();
      await act(async () => listed());
      expect(screen.getByText("still -")).toBeInTheDocument();
      expect(pendingCreates()).toHaveLength(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it("opens the app when a late result says the create went through and the list shows it", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r2")));
    setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    // The list the provider read again shows it.
    act(() => settleLateCreate("r2", { failed: false, error: "", list: [app("old", "blog"), app("n1", "shop")] }));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
    expect(toast.success).toHaveBeenCalledWith("App created");
  });

  it("says why when a late result says the create failed and left nothing, and frees Create", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r3")));
    const { reconcile } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    act(() => settleLateCreate("r3", { failed: true, error: "no configuration file provided" }));
    expect(await screen.findByText("error no configuration file provided")).toBeInTheDocument();
    expect(screen.getByText("still -")).toBeInTheDocument();
    expect(reconcile).toHaveBeenCalled();
    saveApp.mockResolvedValueOnce([app("n1", "shop")]);
    await user.click(screen.getByRole("button", { name: "create" }));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
  });

  it("still says why a late create failed when the agent's list can't be read", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r5")));
    const { reconcile } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    reconcile.mockRejectedValueOnce(new Error("agent busy"));
    act(() => settleLateCreate("r5", { failed: true, error: "pull access denied" }));
    expect(await screen.findByText("error pull access denied")).toBeInTheDocument();
  });

  it("opens the app a late failure left behind with the failure noted, not as created", async () => {
    const user = userEvent.setup();
    const saveApp = vi.fn<SaveApp>(async () => Promise.reject(timeout("r4")));
    const { reconcile, noteDeployFailure } = setup(saveApp);
    await user.click(screen.getByRole("button", { name: "create" }));
    await screen.findByText("still shop");
    reconcile.mockResolvedValueOnce([app("old", "blog"), app("n1", "shop")]);
    act(() => settleLateCreate("r4", { failed: true, error: "port is already allocated" }));
    expect(await screen.findByText("app n1")).toBeInTheDocument();
    expect(noteDeployFailure).toHaveBeenCalledWith("n1", "port is already allocated");
    expect(toast.error).toHaveBeenCalledWith("The app was created but couldn't start", expect.anything());
    expect(toast.success).not.toHaveBeenCalled();
  });
});
