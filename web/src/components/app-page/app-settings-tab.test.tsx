import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { AppSettingsTab } from "@/components/app-page/app-settings-tab";
import type { Ownership } from "@/components/app-page/ownership";
import { AppsContext, SaveFailedError, type App, type AppsContextValue } from "@/context/apps-context-base";
import { suggestAppLook } from "@/lib/app-look";
import type { InstanceView } from "@/lib/templates";
import { fakeNotifications } from "@/test/notifications";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

const APP: App = { id: "a1", serverId: "s1", name: "Shop", version: "3", icon: "", color: "#112233", createdAt: "" };
const detail = {
  base: "b1",
  app: {
    app_id: "a1",
    config: btoa(JSON.stringify({ name: "Shop", description: "Old", color: "#112233", files: [{ filename: "compose.yml" }], variables: [] })),
    files: [{ name: "compose.yml", content: btoa("services: {}\n") }],
    variables: [],
  },
  revision: 1,
  available_revisions: null,
};
// stored is the app read with other fields, as it reads after a change.
const stored = (fields: Record<string, unknown>, base: string) => ({
  ...detail,
  base,
  app: { ...detail.app, config: btoa(JSON.stringify({ ...(JSON.parse(atob(detail.app.config)) as object), ...fields })) },
});
const ctx = { rename: vi.fn(), getApp: vi.fn(), getRevisions: vi.fn(), getPublicKey: vi.fn(), saveApp: vi.fn(), refresh: vi.fn() };
const sse = fakeNotifications();

const INSTANCE = { template_id: "t1", template_name: "twillingate", state: "created", server_id: "s1", key: "k1" } as InstanceView;
const managed: Ownership = { loading: false, error: "", instance: INSTANCE, current: null, reload: vi.fn(async () => {}) };

function tab(app: App, over: { ownership?: Ownership; running?: boolean } = {}, props = { onDetached: vi.fn(), onSaveAsTemplate: vi.fn(), onDelete: vi.fn() }) {
  return (
    <sse.Provider>
      <AppsContext.Provider value={ctx as unknown as AppsContextValue}>
        <AppSettingsTab app={app} ownership={over.ownership ?? null} running={over.running ?? true} savingTemplate={false} {...props} />
      </AppsContext.Provider>
    </sse.Provider>
  );
}

function renderTab(over: { ownership?: Ownership; running?: boolean } = {}) {
  const props = { onDetached: vi.fn(), onSaveAsTemplate: vi.fn(), onDelete: vi.fn() };
  const view = render(tab(APP, over, props));
  return { ...props, unmount: view.unmount, rerender: (app: App) => view.rerender(tab(app, over, props)) };
}

// pickColour opens the icon and colour picker and sets a custom colour.
async function pickColour(user: ReturnType<typeof userEvent.setup>, colour: string) {
  await user.click(screen.getByRole("button", { name: "Change icon and colour" }));
  fireEvent.change(await screen.findByLabelText("Custom colour"), { target: { value: colour } });
  await user.keyboard("{Escape}");
}

describe("AppSettingsTab", () => {
  beforeEach(() => {
    for (const f of Object.values(ctx)) f.mockReset();
    for (const f of Object.values(toast)) f.mockReset();
    ctx.getApp.mockResolvedValue(detail);
    ctx.getRevisions.mockResolvedValue({ current: "b", deployed: "b", revisions: [] });
    ctx.getPublicKey.mockResolvedValue("K");
    ctx.saveApp.mockResolvedValue([]);
    ctx.rename.mockResolvedValue("b2");
  });

  it("renames with one Save, without saving the app", async () => {
    const user = userEvent.setup();
    renderTab();
    expect(await screen.findByDisplayValue("Old")).toBeInTheDocument();
    const save = screen.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    await user.clear(screen.getByRole("textbox", { name: "App name" }));
    expect(save).toBeDisabled();
    await user.type(screen.getByRole("textbox", { name: "App name" }), "Store");
    await user.click(save);
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("App renamed"));
    expect(ctx.rename).toHaveBeenCalledWith("a1", "Store", "b1");
    expect(ctx.saveApp).not.toHaveBeenCalled();
  });

  it("does not count spaces around the name as a change", async () => {
    const user = userEvent.setup();
    renderTab();
    await screen.findByDisplayValue("Old");
    await user.type(screen.getByRole("textbox", { name: "App name" }), "  ");
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("saves a new colour and description through the app's save, redeploying a running app", async () => {
    const user = userEvent.setup();
    renderTab();
    const description = await screen.findByDisplayValue("Old");
    await pickColour(user, "#ff0000");
    await user.clear(description);
    await user.type(description, "A small shop");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Saved"));
    const body = ctx.saveApp.mock.calls[0][0] as { draft: boolean; config: Record<string, unknown> };
    expect(body.draft).toBe(false);
    expect(body.config).toMatchObject({ color: "#ff0000", description: "A small shop" });
    expect(ctx.rename).not.toHaveBeenCalled();
  });

  it("is clean after a save even when the description can't be read back, so it never saves twice", async () => {
    const user = userEvent.setup();
    renderTab();
    const description = await screen.findByDisplayValue("Old");
    ctx.getApp.mockRejectedValue(new Error("agent offline"));
    await user.type(description, "!");
    ctx.getApp.mockResolvedValueOnce(detail);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Saved"));
    expect(await screen.findByText(/Couldn't read the description/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    expect(ctx.saveApp).toHaveBeenCalledTimes(1);
  });

  it("offers the same icon and colour picker as the create form, and picks automatically from the name", async () => {
    const user = userEvent.setup();
    renderTab();
    await screen.findByDisplayValue("Old");
    await user.click(screen.getByRole("button", { name: "Change icon and colour" }));
    await user.click(await screen.findByRole("button", { name: "Database" }));
    await user.click(screen.getByRole("button", { name: "Pick automatically from the name" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Saved"));
    expect(ctx.saveApp.mock.calls[0][0]).toMatchObject({ config: suggestAppLook("Shop") });
  });

  it("keeps the user's colour when the rename went through and the rest failed to save", async () => {
    const user = userEvent.setup();
    const { rerender } = renderTab();
    await screen.findByDisplayValue("Old");
    // The rename lands and the list refreshes with it before the save fails.
    ctx.rename.mockImplementation(async () => {
      ctx.getApp.mockResolvedValue(stored({ name: "Store" }, "b2"));
      rerender({ ...APP, name: "Store" });
      return "b2";
    });
    ctx.saveApp.mockRejectedValueOnce(new Error("agent offline"));
    await user.clear(screen.getByRole("textbox", { name: "App name" }));
    await user.type(screen.getByRole("textbox", { name: "App name" }), "Store");
    await pickColour(user, "#ff0000");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Couldn't save", { description: "agent offline" }));
    await user.click(screen.getByRole("button", { name: "Change icon and colour" }));
    expect(await screen.findByLabelText("Custom colour")).toHaveValue("#ff0000");
    await user.keyboard("{Escape}");
    expect(screen.getByRole("textbox", { name: "App name" })).toHaveValue("Store");
    // Still unsaved: Save is offered again, and its own rename doesn't make
    // the form outdated.
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(ctx.saveApp).toHaveBeenCalledTimes(2));
    expect(ctx.saveApp.mock.calls[1][0]).toMatchObject({ base: "b2", config: { name: "Store", color: "#ff0000" } });
  });

  it("keeps the change as a draft for a stopped app, and says when it goes live", async () => {
    const user = userEvent.setup();
    renderTab({ running: false });
    const description = await screen.findByDisplayValue("Old");
    await user.type(description, "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(toast.success).toHaveBeenCalledWith("Saved", { description: "It goes live with the app's next deploy." }),
    );
    expect((ctx.saveApp.mock.calls[0][0] as { draft: boolean }).draft).toBe(true);
  });

  it("lets a template-managed app change only its name", async () => {
    const user = userEvent.setup();
    renderTab({ ownership: managed });
    expect(await screen.findByText("Icon, colour and description are set by template twillingate.")).toBeInTheDocument();
    expect(screen.getByLabelText("Description")).toBeDisabled();
    expect(screen.getByRole("button", { name: "Change icon and colour" })).toBeDisabled();
    await user.type(screen.getByRole("textbox", { name: "App name" }), "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(ctx.rename).toHaveBeenCalledWith("a1", "Shop!", "b1"));
    expect(ctx.saveApp).not.toHaveBeenCalled();
  });

  it("treats an app whose instance is gone as an ordinary app, but locks it while the instance is looked up", async () => {
    const gone: Ownership = { loading: false, error: "", instance: null, current: null, reload: vi.fn(async () => {}) };
    const { unmount } = renderTab({ ownership: gone });
    expect(await screen.findByDisplayValue("Old")).toBeEnabled();
    expect(screen.getByRole("button", { name: "Change icon and colour" })).toBeEnabled();
    expect(screen.queryByText(/are set by/)).not.toBeInTheDocument();
    // Its template section offers to start a template from it.
    expect(screen.getByRole("button", { name: "Save as template" })).toBeInTheDocument();
    // It says what a template takes from the app, and what stays.
    expect(
      screen.getByText("Start a template from this app: its files, name, icon and colour. Its variable values, hostnames and backups stay with the app, which stays as it is."),
    ).toBeInTheDocument();
    unmount();
    renderTab({ ownership: { ...gone, loading: true } });
    await screen.findByDisplayValue("Old");
    expect(screen.getByRole("button", { name: "Change icon and colour" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Save as template" })).not.toBeInTheDocument();
  });

  it("says when the description can't be read, and still renames", async () => {
    const user = userEvent.setup();
    ctx.getApp.mockRejectedValueOnce(new Error("agent offline"));
    renderTab();
    expect(await screen.findByText(/Couldn't read the description: agent offline/)).toBeInTheDocument();
    expect(screen.getByLabelText("Description")).toBeDisabled();
    await user.type(screen.getByRole("textbox", { name: "App name" }), "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(ctx.rename).toHaveBeenCalledWith("a1", "Shop!", "b1"));
  });

  it("reports a refused save, and re-reads the list when a template took the app over", async () => {
    const user = userEvent.setup();
    ctx.saveApp.mockRejectedValueOnce(new Error("this app is managed by template twillingate: update the instance or unlink it"));
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("This app is managed by a template", expect.anything()));
    expect(ctx.refresh).toHaveBeenCalled();
  });

  it("re-seeds the form when the app's saved name changes elsewhere", async () => {
    const user = userEvent.setup();
    const { rerender } = renderTab();
    const description = await screen.findByDisplayValue("Old");
    await user.type(description, "!");
    ctx.getApp.mockResolvedValue(stored({ name: "Store" }, "b2"));
    rerender({ ...APP, name: "Store" });
    expect(await screen.findByDisplayValue("Store")).toBe(screen.getByRole("textbox", { name: "App name" }));
    // What the user typed stays, and is saved from the new read.
    expect(description).toHaveValue("Old!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(ctx.saveApp).toHaveBeenCalled());
    expect(ctx.saveApp.mock.calls[0][0]).toMatchObject({ base: "b2", config: { name: "Store", description: "Old!" } });
    expect(ctx.rename).not.toHaveBeenCalled();
  });

  it("keeps what the user typed when the same field changed elsewhere, and says so", async () => {
    const user = userEvent.setup();
    const { rerender } = renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.getApp.mockResolvedValue(stored({ description: "Theirs", color: "#00ff00" }, "b2"));
    rerender({ ...APP, color: "#00ff00" });
    expect(await screen.findByText(/This app was changed meanwhile/)).toBeInTheDocument();
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "Reload" }));
    expect(await screen.findByDisplayValue("Theirs")).toBeInTheDocument();
    expect(screen.queryByText(/This app was changed meanwhile/)).not.toBeInTheDocument();
  });

  it("keeps what the user typed when the read after a failed save finds the field changed elsewhere", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.saveApp.mockImplementationOnce(async () => {
      ctx.getApp.mockResolvedValue(stored({ description: "Theirs" }, "b2"));
      throw new Error("agent offline");
    });
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Couldn't save", { description: "agent offline" }));
    expect(await screen.findByText(/This app was changed meanwhile/)).toBeInTheDocument();
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
  });

  it("says at once that a save failed, without waiting for the read after it", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.saveApp.mockImplementationOnce(async () => {
      ctx.getApp.mockReturnValue(new Promise(() => {})); // the agent went silent
      throw new Error("agent offline");
    });
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Couldn't save", { description: "agent offline" }));
    expect(await screen.findByRole("button", { name: "Save" })).toBeEnabled();
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
    expect(ctx.getApp).toHaveBeenCalledTimes(3); // the form's, the save's and the one after it
  });

  it("keeps what the user typed when Retry finds the field changed elsewhere", async () => {
    const user = userEvent.setup();
    const { rerender } = renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.getApp.mockRejectedValueOnce(new Error("agent offline"));
    rerender({ ...APP, color: "#00ff00" });
    const retry = await screen.findByRole("button", { name: "Retry" });
    ctx.getApp.mockResolvedValue(stored({ description: "Theirs", color: "#00ff00" }, "b2"));
    await user.click(retry);
    expect(await screen.findByText(/This app was changed meanwhile/)).toBeInTheDocument();
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
  });

  it("says a change was saved when only its deploy failed", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.saveApp.mockImplementationOnce(async () => {
      ctx.getApp.mockResolvedValue(stored({ description: "Old!" }, "b2"));
      throw new SaveFailedError("port is already allocated");
    });
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Saved, but the app couldn't be deployed", {
        description: "port is already allocated. Redeploy it from the app page.",
      }),
    );
    expect(toast.error).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("says a change couldn't be saved when the agent failed before storing it", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    ctx.saveApp.mockRejectedValueOnce(new SaveFailedError("disk full"));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Couldn't save", { description: "disk full" }));
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
  });

  it("keeps what the user typed when the app changed meanwhile, and offers to reload it", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(await screen.findByDisplayValue("Old"), "!");
    // Changed elsewhere; the list doesn't say so yet.
    ctx.getApp.mockResolvedValue(stored({ description: "Theirs" }, "b9"));
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/This app was changed meanwhile/)).toBeInTheDocument();
    expect(ctx.saveApp).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
    expect(screen.getByLabelText("Description")).toHaveValue("Old!");
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "Reload" }));
    expect(await screen.findByDisplayValue("Theirs")).toBeInTheDocument();
    expect(screen.queryByText(/This app was changed meanwhile/)).not.toBeInTheDocument();
    await user.type(screen.getByLabelText("Description"), "!");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(ctx.saveApp).toHaveBeenCalledTimes(1));
    expect(ctx.saveApp.mock.calls[0][0]).toMatchObject({ base: "b9", config: { description: "Theirs!" } });
  });

  it("starts a template from the app, and deletes it from the Danger zone", async () => {
    const user = userEvent.setup();
    const props = renderTab();
    await user.click(screen.getByRole("button", { name: "Save as template" }));
    expect(props.onSaveAsTemplate).toHaveBeenCalled();
    expect(screen.getByRole("region", { name: "Danger zone" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Delete app…" }));
    expect(props.onDelete).toHaveBeenCalled();
  });
});
