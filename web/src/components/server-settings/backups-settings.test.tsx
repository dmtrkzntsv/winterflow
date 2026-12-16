import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { BackupsSettings } from "@/components/server-settings/backups-settings";
import { WaitTimeoutError, type Notification } from "@/context/notifications-context-base";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const field = () => screen.findByLabelText("Keep copies for (days)");

async function typeDays(value: string) {
  const user = userEvent.setup();
  const input = await field();
  await user.clear(input);
  if (value) await user.type(input, value);
  return user;
}

const withRetention = (days: number, base = "b-backups") => {
  const a = settingsAnswer();
  return settingsAnswer({ settings: { ...a.settings, backups: { retention_days: days } }, bases: { ...a.bases, backups: base } });
};

describe("BackupsSettings", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("loads the stored retention", async () => {
    renderSection((p) => <BackupsSettings {...p} />);
    expect(await field()).toHaveValue(180);
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("validates the bounds", async () => {
    renderSection((p) => <BackupsSettings {...p} />);
    await typeDays("36501");
    expect(screen.getByText("At most 36500.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await typeDays("1.5");
    expect(screen.getByText("Enter a whole number.")).toBeInTheDocument();
    await typeDays("-1");
    expect(screen.getByText("0, or at least 1.")).toBeInTheDocument();
    await typeDays("");
    expect(screen.getByText("Enter a number.")).toBeInTheDocument();
  });

  it("sends its section and base", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    view.waitFor.mockResolvedValue({ status: 0, payload: { settings: withRetention(365, "b2").settings, bases: { backups: "b2" } } } as Notification);
    const user = await typeDays("365");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", backups: { retention_days: 365 }, bases: { backups: "b-backups" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());
    expect(await field()).toHaveValue(365);
  });

  it("shows a refusal and keeps the change", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    view.waitFor.mockResolvedValue({ status: 1, error: "These settings were changed meanwhile. Reload and try again." } as Notification);
    const user = await typeDays("365");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Couldn't save: These settings were changed meanwhile. Reload and try again.")).toBeInTheDocument();
    expect(await field()).toHaveValue(365);
  });

  it("reads again after a refusal, so a stale form can be reloaded", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    view.waitFor.mockResolvedValue({ status: 1, error: "These settings were changed meanwhile. Reload and try again." } as Notification);
    const user = await typeDays("365");
    // Someone else saved; this page missed the event.
    view.stored(withRetention(90, "b-other"));
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("These settings changed on the server.")).toBeInTheDocument();
    expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(365);
    await user.click(screen.getByRole("button", { name: "Reload" }));
    expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(90);
  });

  it("asks before shortening retention, also from no limit", async () => {
    for (const from of [180, 0]) {
      const view = renderSection((p) => <BackupsSettings {...p} />, { answer: withRetention(from) });
      const user = await typeDays("30");
      await user.click(screen.getByRole("button", { name: "Save" }));
      const dialog = await screen.findByRole("alertdialog");
      expect(within(dialog).getByText("Copies older than 30 days will be deleted. This can't be undone.")).toBeInTheDocument();
      expect(view.saved()).toHaveLength(0);
      await user.click(within(dialog).getByRole("button", { name: "Save" }));
      await waitFor(() => expect(view.saved()).toHaveLength(1));
      expect(view.saved()[0]).toMatchObject({ backups: { retention_days: 30 } });
      view.unmount();
    }
  });

  it("asks before a save that resumes paused cleanup, also unchanged", async () => {
    const cleanup = { id: "backups.cleanup", section: "backups", key: "retention_days", severity: "error" as const, message: "Cleanup is paused." };
    const answer = { ...withRetention(30), problems: [cleanup] };
    const view = renderSection((p) => <BackupsSettings {...p} />, { answer });
    const user = userEvent.setup();
    const save = await screen.findByRole("button", { name: "Save" });
    await waitFor(() => expect(save).toBeEnabled());
    await user.click(save);
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Resume deleting older backup copies?")).toBeInTheDocument();
    expect(within(dialog).getByText("Cleanup is paused now. Once saved, copies older than 30 days will be deleted. This can't be undone.")).toBeInTheDocument();
    expect(view.saved()).toHaveLength(0);
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", backups: { retention_days: 30 }, bases: { backups: "b-backups" } });
    view.unmount();

    // Keeping every copy deletes nothing: no question.
    const keepAll = renderSection((p) => <BackupsSettings {...p} />, { answer: { ...withRetention(0), problems: [cleanup] } });
    const button = await screen.findByRole("button", { name: "Save" });
    await waitFor(() => expect(button).toBeEnabled());
    await user.click(button);
    await waitFor(() => expect(keepAll.saved()).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  });

  it("does not ask when lengthening or removing the limit", async () => {
    for (const to of ["365", "0"]) {
      const view = renderSection((p) => <BackupsSettings {...p} />, { answer: withRetention(30) });
      const user = await typeDays(to);
      await user.click(screen.getByRole("button", { name: "Save" }));
      await waitFor(() => expect(view.saved()).toHaveLength(1));
      expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
      view.unmount();
    }
  });

  it("follows the server while unchanged", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    expect(await field()).toHaveValue(180);
    view.changed(withRetention(90, "b-other"));
    await waitFor(() => expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(90));
    expect(screen.queryByText("These settings changed on the server.")).not.toBeInTheDocument();
  });

  it("keeps unsaved changes when the settings change", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    const user = await typeDays("365");
    view.changed(withRetention(90, "b-other"));
    expect(await screen.findByText("These settings changed on the server.")).toBeInTheDocument();
    expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(365);
    // A save now sends the base the form was loaded with: the agent decides.
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toMatchObject({ bases: { backups: "b-backups" } });
  });

  it("reloads the server's settings when asked", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    const user = await typeDays("365");
    view.changed(withRetention(90, "b-other"));
    await user.click(await screen.findByRole("button", { name: "Reload" }));
    expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(90);
    expect(screen.queryByText("These settings changed on the server.")).not.toBeInTheDocument();
  });

  it("shows the reported settings after a lost answer", async () => {
    const view = renderSection((p) => <BackupsSettings {...p} />);
    view.waitFor.mockRejectedValue(new WaitTimeoutError());
    const user = await typeDays("365");
    const reads = () => view.api.calls.filter((c) => c.path === "/api/v1/server/get-settings").length;
    view.changed(withRetention(180)); // the same answer: nothing to show yet
    const before = reads();
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("The server didn't confirm the change. These are the settings it last reported.")).toBeInTheDocument();
    expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(180);
    await waitFor(() => expect(reads()).toBe(before + 1));
    // What the agent then reports replaces the form.
    view.changed(withRetention(365, "b-new"));
    await waitFor(() => expect(screen.getByLabelText("Keep copies for (days)")).toHaveValue(365));
  });

  it("offline is read-only", async () => {
    renderSection((p) => <BackupsSettings {...p} />, { online: false });
    expect(await field()).toBeDisabled();
    expect(screen.getByText(/^Server is offline\. As of /)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("an older agent gets the update hint", async () => {
    const a = settingsAnswer();
    renderSection((p) => <BackupsSettings {...p} />, {
      supported: false,
      answer: { ...a, settings: { exec: a.settings.exec }, bases: {}, ingress: null, monitoring: null },
    });
    expect(await screen.findByText("Update the server's agent to change these settings here.")).toBeInTheDocument();
    expect(screen.queryByLabelText("Keep copies for (days)")).not.toBeInTheDocument();
  });

  it("shows no values for a section the agent hasn't reported", async () => {
    const a = settingsAnswer();
    renderSection((p) => <BackupsSettings {...p} />, { answer: { ...a, settings: { ...a.settings, backups: undefined } } });
    expect(await screen.findByText("The agent hasn't reported these settings yet.")).toBeInTheDocument();
    expect(screen.queryByLabelText("Keep copies for (days)")).not.toBeInTheDocument();
  });

  it("lists its problems above the fields, errors first", async () => {
    renderSection((p) => <BackupsSettings {...p} />, {
      answer: settingsAnswer({
        problems: [
          { id: "value.backups.retention_days", section: "backups", key: "retention_days", severity: "warning", message: "Retention was unusable." },
          { id: "backups.cleanup", section: "backups", severity: "error", message: "Cleanup of old backups is paused." },
          { id: "ingress.running", section: "ingress", severity: "error", message: "Ingress isn't running." },
        ],
      }),
    });
    const list = await screen.findByRole("list", { name: "Problems" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "Cleanup of old backups is paused.",
      "Retention was unusable.",
    ]);
  });
});
