import type { ReactNode } from "react";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { CommandsSettings } from "@/components/server-settings/commands-settings";
import { NotificationsContext, type Notification, type NotificationsContextValue } from "@/context/notifications-context-base";
import { fakeAPI } from "@/test/fake-api";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const waitFor_ = vi.fn<(ref: string) => Promise<Notification>>();
const notifications = { connected: true, subscribe: () => () => {}, waitFor: waitFor_ } as unknown as NotificationsContextValue;
const wrap = (ui: ReactNode) => <NotificationsContext.Provider value={notifications}>{ui}</NotificationsContext.Provider>;

const STORED = { timeout_seconds: 90, output_bytes: 1 << 20, per_app: 5, per_server: 50 };

let api: ReturnType<typeof fakeAPI>;

function renderSettings(props: { online?: boolean; canSave?: boolean; updatedAt?: string | null } = {}) {
  api = fakeAPI({
    "/api/v1/server/get-settings": { settings: { exec: STORED }, updated_at: props.updatedAt === undefined ? "2026-12-14T09:00:00Z" : props.updatedAt },
    "/api/v1/server/update-settings": { request_id: "save" },
  });
  return render(wrap(<CommandsSettings serverId="s1" online={props.online ?? true} canSave={props.canSave ?? true} />));
}

describe("CommandsSettings", () => {
  beforeEach(() => {
    waitFor_.mockReset();
  });

  it("shows the server's limits in minutes and MiB, with when the agent reported them", async () => {
    renderSettings();
    expect(await screen.findByLabelText("Timeout (minutes)")).toHaveValue(1.5);
    expect(screen.getByLabelText("Output kept per run (MiB)")).toHaveValue(1);
    expect(screen.getByLabelText("Runs at a time per app")).toHaveValue(5);
    expect(screen.getByLabelText("Runs at a time on the server")).toHaveValue(50);
    expect(screen.getByLabelText("Timeout (minutes)")).toHaveAttribute("max", "1440");
    expect(screen.getByLabelText("Output kept per run (MiB)")).toHaveAttribute("max", "64");
    expect(screen.getByText(/about 20 times this on disk/)).toBeInTheDocument();
    expect(screen.getByText(/^As of /)).toBeInTheDocument();
    expect(api.calls[0].query).toBe("?server_id=s1");
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("says the values are the defaults when the agent never reported them", async () => {
    renderSettings({ updatedAt: null });
    expect(await screen.findByText(/they are the defaults/)).toBeInTheDocument();
  });

  it("won't save a value over its ceiling or under its minimum", async () => {
    const user = userEvent.setup();
    renderSettings();
    const timeout = await screen.findByLabelText("Timeout (minutes)");
    await user.clear(timeout);
    await user.type(timeout, "1441");
    expect(screen.getByText("At most 1440 minutes.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.clear(timeout);
    await user.type(timeout, "10");
    const output = screen.getByLabelText("Output kept per run (MiB)");
    await user.clear(output);
    await user.type(output, "0.01");
    expect(screen.getByText(/At least 64 KiB/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.clear(output);
    await user.type(output, "65");
    expect(screen.getByText("At most 64 MiB.")).toBeInTheDocument();
    await user.clear(output);
    await user.type(output, "1");
    const perApp = screen.getByLabelText("Runs at a time per app");
    await user.clear(perApp);
    await user.type(perApp, "51");
    expect(screen.getByText("At most 50.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("saves the four values, keeping an untouched one exactly as stored", async () => {
    const user = userEvent.setup();
    const saved = { ...STORED, per_app: 8 };
    waitFor_.mockResolvedValue({ status: 0, payload: { settings: { exec: saved }, warning: "settings.json was unreadable" } } as Notification);
    renderSettings();
    const perApp = await screen.findByLabelText("Runs at a time per app");
    await user.clear(perApp);
    await user.type(perApp, "8");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.posted("/api/v1/server/update-settings")).toHaveLength(1));
    expect(api.posted("/api/v1/server/update-settings")[0]).toEqual({ server_id: "s1", exec: { ...STORED, per_app: 8 } });
    expect(await screen.findByText("settings.json was unreadable")).toBeInTheDocument();
    expect(screen.getByLabelText("Runs at a time per app")).toHaveValue(8);
  });

  it("shows the agent's refusal", async () => {
    const user = userEvent.setup();
    waitFor_.mockResolvedValue({ status: 1, error: "per_app must be 1..50" } as Notification);
    renderSettings();
    const perApp = await screen.findByLabelText("Runs at a time per app");
    await user.clear(perApp);
    await user.type(perApp, "7");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/per_app must be 1..50/)).toBeInTheDocument();
  });

  it("is read-only while the server is offline", async () => {
    renderSettings({ online: false });
    // When the copy was taken matters most then.
    expect(await screen.findByText(/^Server is offline\. As of /)).toBeInTheDocument();
    for (const input of screen.getAllByRole("spinbutton")) expect(input).toBeDisabled();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("is read-only on an agent that can't save settings", async () => {
    renderSettings({ canSave: false });
    expect(await screen.findByText(/^Update the server's agent to change these\./)).toBeInTheDocument();
    for (const input of screen.getAllByRole("spinbutton")) expect(input).toBeDisabled();
  });
});
