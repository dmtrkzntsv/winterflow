import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { CommandsSettings } from "@/components/server-settings/commands-settings";
import type { Notification } from "@/context/notifications-context-base";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const STORED = { timeout_seconds: 90, output_bytes: 1 << 20, per_app: 5, per_server: 50 };

let view: ReturnType<typeof renderSection>;
let waitFor_: ReturnType<typeof renderSection>["waitFor"];

function renderSettings(props: { online?: boolean; canSave?: boolean; updatedAt?: string | null } = {}) {
  // An agent from before the server sections: exec alone, no bases.
  const answer = settingsAnswer({
    settings: { exec: STORED },
    bases: {},
    ingress: null,
    monitoring: null,
    updated_at: props.updatedAt === undefined ? "2026-12-14T09:00:00Z" : props.updatedAt,
  });
  view = renderSection(
    (p) => <CommandsSettings serverId={p.serverId} state={p.state} online={p.online} canSave={props.canSave ?? true} />,
    { answer, online: props.online ?? true },
  );
  waitFor_ = view.waitFor;
  return view;
}

describe("CommandsSettings", () => {
  afterEach(() => vi.unstubAllGlobals());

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
    expect(view.api.calls[0].query).toBe("?server_id=s1");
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
    renderSettings();
    waitFor_.mockResolvedValue({ status: 0, payload: { settings: { exec: saved }, warning: "settings.json was unreadable" } } as Notification);
    const perApp = await screen.findByLabelText("Runs at a time per app");
    await user.clear(perApp);
    await user.type(perApp, "8");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", exec: { ...STORED, per_app: 8 } });
    expect(await screen.findByText("settings.json was unreadable")).toBeInTheDocument();
    expect(screen.getByLabelText("Runs at a time per app")).toHaveValue(8);
  });

  it("offers Save unchanged while a save clears one of its problems", async () => {
    const user = userEvent.setup();
    const answer = settingsAnswer({
      settings: { exec: STORED },
      problems: [{ id: "value.exec.per_app", section: "exec", key: "per_app", severity: "warning", message: "exec.per_app is not an integer; using 5" }],
    });
    view = renderSection(
      (p) => <CommandsSettings serverId={p.serverId} state={p.state} online={p.online} canSave />,
      { answer },
    );
    const save = await screen.findByRole("button", { name: "Save" });
    await waitFor(() => expect(save).toBeEnabled());
    await user.click(save);
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", exec: STORED });
    view.unmount();

    // Another section's problem leaves it off.
    renderSection((p) => <CommandsSettings serverId={p.serverId} state={p.state} online={p.online} canSave />, {
      answer: settingsAnswer({ settings: { exec: STORED }, problems: [{ id: "section.backups", section: "backups", severity: "warning", message: "x" }] }),
    });
    expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("shows the agent's refusal", async () => {
    const user = userEvent.setup();
    renderSettings();
    waitFor_.mockResolvedValue({ status: 1, error: "per_app must be 1..50" } as Notification);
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
