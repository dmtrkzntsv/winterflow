import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { PortsSettings } from "@/components/server-settings/ports-settings";
import type { Notification } from "@/context/notifications-context-base";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

describe("PortsSettings", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("loads the stored range", async () => {
    renderSection((p) => <PortsSettings {...p} />);
    expect(await screen.findByLabelText("First port")).toHaveValue(20000);
    expect(screen.getByLabelText("Last port")).toHaveValue(29999);
  });

  it("validates the bounds", async () => {
    const user = userEvent.setup();
    renderSection((p) => <PortsSettings {...p} />);
    const low = await screen.findByLabelText("First port");
    await user.clear(low);
    await user.type(low, "0");
    expect(screen.getByText("At least 1.")).toBeInTheDocument();
    await user.clear(low);
    await user.type(low, "65536");
    expect(screen.getByText("At most 65535.")).toBeInTheDocument();
    await user.clear(low);
    await user.type(low, "30000");
    expect(screen.getByText("Must not be below the first port.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("sends its section and base", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <PortsSettings {...p} />);
    view.waitFor.mockResolvedValue({ status: 0, payload: { settings: settingsAnswer().settings } } as Notification);
    const high = await screen.findByLabelText("Last port");
    await user.clear(high);
    await user.type(high, "20999");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", ports: { low: 20000, high: 20999 }, bases: { ports: "b-ports" } });
  });

  it("shows a refusal", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <PortsSettings {...p} />);
    view.waitFor.mockResolvedValue({ status: 1, error: "the settings file can't be read" } as Notification);
    const high = await screen.findByLabelText("Last port");
    await user.clear(high);
    await user.type(high, "21000");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Couldn't save: the settings file can't be read")).toBeInTheDocument();
  });
});
