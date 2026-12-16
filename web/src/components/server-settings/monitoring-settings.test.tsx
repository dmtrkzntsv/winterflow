import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { MonitoringSettingsSection } from "@/components/server-settings/monitoring-settings";
import type { Notification } from "@/context/notifications-context-base";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const interval = () => screen.findByLabelText("Scan disk usage every (minutes)");

describe("MonitoringSettingsSection", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("loads the stored settings and what runs now", async () => {
    renderSection((p) => <MonitoringSettingsSection {...p} />, { answer: settingsAnswer({ monitoring: { metrics: true, disk_scan: false } }) });
    expect(await interval()).toHaveValue(60);
    expect(screen.getByRole("switch", { name: "Collect metrics" })).toBeChecked();
    expect(screen.getByText("Right now metrics are collected and disk usage is not scanned.")).toBeInTheDocument();
  });

  it("validates the bounds", async () => {
    const user = userEvent.setup();
    renderSection((p) => <MonitoringSettingsSection {...p} />);
    const input = await interval();
    await user.clear(input);
    await user.type(input, "4");
    expect(screen.getByText("0, or at least 5.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.clear(input);
    await user.type(input, "525601");
    expect(screen.getByText("At most 525600.")).toBeInTheDocument();
    await user.clear(input);
    await user.type(input, "0");
    expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();
  });

  it("sends its section and base", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <MonitoringSettingsSection {...p} />);
    view.waitFor.mockResolvedValue({ status: 0, payload: { settings: settingsAnswer().settings } } as Notification);
    await interval();
    await user.click(screen.getByRole("switch", { name: "Collect metrics" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({
      server_id: "s1",
      monitoring: { enabled: false, disk_interval_minutes: 60 },
      bases: { monitoring: "b-monitoring" },
    });
  });

  it("shows a refusal", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <MonitoringSettingsSection {...p} />);
    view.waitFor.mockResolvedValue({ status: 1, error: "monitoring: disk_interval_minutes must be 0 (off) or 5..525600" } as Notification);
    const input = await interval();
    await user.clear(input);
    await user.type(input, "10");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/must be 0 \(off\) or 5\.\.525600/)).toBeInTheDocument();
  });
});
