import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { toast } from "sonner";

import { IngressSettingsSection } from "@/components/server-settings/ingress-settings";
import { WaitTimeoutError, type Notification } from "@/context/notifications-context-base";
import type { IngressSettings } from "@/lib/server-settings";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const STORED: IngressSettings = { enabled: true, acme_email: "ops@example.com", rate_limit_rps: 2.5, rate_limit_burst: 100, trusted_proxies: ["10.0.0.0/8"] };

const withIngress = (ingress: IngressSettings, over = {}) => {
  const a = settingsAnswer();
  return settingsAnswer({ settings: { ...a.settings, ingress }, ...over });
};

const DOWN = { id: "ingress.running", section: "ingress", key: "enabled", severity: "error" as const, message: "Ingress isn't running: port 80 or 443 is already taken by another program." };

const LOST = "The server didn't confirm the change. These are the settings it last reported.";

describe("IngressSettingsSection", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.mocked(toast.success).mockReset();
    vi.mocked(toast.error).mockReset();
  });

  it("loads the stored settings and the ports it listens on", async () => {
    const user = userEvent.setup();
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    expect(await screen.findByRole("switch", { name: "Use ingress" })).toBeChecked();
    expect(screen.getByLabelText("Let's Encrypt email")).toHaveValue("ops@example.com");
    expect(screen.getByText(/Uses port 80 for HTTP and 443 for HTTPS/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByLabelText("Requests per second per visitor")).toHaveValue(2.5);
    expect(screen.getByLabelText("Burst")).toHaveValue(100);
    expect(screen.getByLabelText("Trusted proxies")).toHaveValue("10.0.0.0/8");
  });

  it("says what it does while off", async () => {
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress({ ...STORED, enabled: false }) });
    expect(await screen.findByText(/^Ingress is off\. Turn it on/)).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Use ingress" })).not.toBeChecked();
  });

  it("validates the bounds", async () => {
    const user = userEvent.setup();
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.clear(email);
    await user.type(email, "{{env.X}}@example.com");
    expect(screen.getByText("Can't contain { or }.")).toBeInTheDocument();
    await user.clear(email);
    await user.type(email, "not an address");
    expect(screen.getByText("Enter one address, like name@example.com.")).toBeInTheDocument();
    await user.clear(email);
    // 130 letters of two bytes each: too long for the agent, though fewer than 254 characters.
    await user.type(email, `${"é".repeat(130)}@example.com`);
    expect(screen.getByText("Too long: an address can have at most 254 bytes, and some letters take more than one.")).toBeInTheDocument();
    await user.clear(email);
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    const rps = screen.getByLabelText("Requests per second per visitor");
    await user.clear(rps);
    await user.type(rps, "100001");
    expect(screen.getByText("At most 100000.")).toBeInTheDocument();
    await user.clear(rps);
    await user.type(rps, "0");
    const burst = screen.getByLabelText("Burst");
    await user.clear(burst);
    await user.type(burst, "0");
    expect(screen.getByText("At least 1.")).toBeInTheDocument();
    await user.clear(burst);
    await user.type(burst, "10");
    const proxies = screen.getByLabelText("Trusted proxies");
    await user.clear(proxies);
    await user.type(proxies, "example.com");
    expect(screen.getByText("example.com is not an address or a range like 10.0.0.0/8.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("sends its section and base", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    view.waitFor.mockResolvedValue({ status: 0, payload: { settings: withIngress(STORED).settings } } as Notification);
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.clear(email);
    await user.type(email, "me@example.com");
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    const proxies = screen.getByLabelText("Trusted proxies");
    await user.type(proxies, "\n2001:db8::1");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({
      server_id: "s1",
      ingress: { enabled: true, acme_email: "me@example.com", rate_limit_rps: 2.5, rate_limit_burst: 100, trusted_proxies: ["10.0.0.0/8", "2001:db8::1"] },
      bases: { ingress: "b-ingress" },
    });
  });

  it("shows a refusal", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    view.waitFor.mockResolvedValue({ status: 1, error: "ingress: acme_email must be one plain address, like name@example.com" } as Notification);
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.type(email, "m");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/acme_email must be one plain address/)).toBeInTheDocument();
  });

  it("asks before turning ingress off", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    await user.click(await screen.findByRole("switch", { name: "Use ingress" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Every domain on this server stops working until you turn it on again.")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(view.saved()).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Turn off" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toMatchObject({ ingress: { enabled: false } });
  });

  it("turns ingress on without asking", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress({ ...STORED, enabled: false }) });
    await user.click(await screen.findByRole("switch", { name: "Use ingress" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
  });

  it("try again resends the stored ingress", async () => {
    const user = userEvent.setup();
    const reload = { id: "ingress.reload", section: "ingress", severity: "error" as const, message: "A reload failed; the previous routing is still active." };
    // A newer agent may answer keys this page doesn't know: never sent back.
    const view = renderSection((p) => <IngressSettingsSection {...p} />, {
      answer: withIngress({ ...STORED, future_key: 1 } as IngressSettings, { problems: [DOWN, reload] }),
    });
    view.waitFor.mockResolvedValue({ status: 0, payload: { settings: withIngress(STORED).settings, problems: [], bases: { ingress: "b-ingress" } } } as Notification);
    // An unsaved edit is not what Try again sends.
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.type(email, "x");
    const buttons = screen.getAllByRole("button", { name: "Try again" });
    expect(buttons).toHaveLength(2);
    await user.click(buttons[0]);
    await waitFor(() => expect(view.saved()).toHaveLength(1));
    expect(view.saved()[0]).toEqual({ server_id: "s1", ingress: STORED, bases: { ingress: "b-ingress" } });
    await waitFor(() => expect(screen.queryByText(DOWN.message)).not.toBeInTheDocument());
    expect(screen.getByLabelText("Let's Encrypt email")).toHaveValue("ops@example.comx");
  });

  it("offers no Try again for other problems or while offline", async () => {
    const warn = { id: "ingress.trusted_proxies", section: "ingress", severity: "warning" as const, message: "Every address is trusted." };
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [warn] }) });
    expect(await screen.findByText("Every address is trusted.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
    view.unmount();
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [DOWN] }), online: false });
    expect(await screen.findByText(DOWN.message)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
  });

  it("try again reads the settings again after a refusal", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [DOWN] }) });
    view.waitFor.mockResolvedValue({ status: 1, error: "port 80 is still taken" } as Notification);
    const reads = () => view.api.calls.filter((c) => c.path === "/api/v1/server/get-settings").length;
    await user.click(await screen.findByRole("button", { name: "Try again" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Couldn't try again", { description: "port 80 is still taken" }));
    await waitFor(() => expect(reads()).toBe(2));
    expect(screen.queryByText(LOST)).not.toBeInTheDocument();
  });

  it("try again says when the answer was lost", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [DOWN] }) });
    view.waitFor.mockRejectedValue(new WaitTimeoutError());
    const reads = () => view.api.calls.filter((c) => c.path === "/api/v1/server/get-settings").length;
    await user.click(await screen.findByRole("button", { name: "Try again" }));
    expect(await screen.findByText(LOST)).toBeInTheDocument();
    await waitFor(() => expect(reads()).toBe(2));
    expect(toast.error).not.toHaveBeenCalled();
    // A later save starts afresh: the line goes.
    view.waitFor.mockReturnValue(new Promise<Notification>(() => {}));
    await user.type(screen.getByLabelText("Let's Encrypt email"), "x");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByText(LOST)).not.toBeInTheDocument());
  });

  it("doesn't save and try again at once", async () => {
    const user = userEvent.setup();
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [DOWN] }) });
    // The waits never end: whichever starts first stays under way.
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.type(email, "x");
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "Trying…" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("offers no Try again while a save is under way", async () => {
    const user = userEvent.setup();
    renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED, { problems: [DOWN] }) });
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.type(email, "x");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("button", { name: "Saving…" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Try again" })).toBeDisabled();
  });

  it("shows no success for a save that ends after the page closed", async () => {
    const user = userEvent.setup();
    const view = renderSection((p) => <IngressSettingsSection {...p} />, { answer: withIngress(STORED) });
    let answer: (n: Notification) => void = () => {};
    view.waitFor.mockImplementation(() => new Promise<Notification>((r) => (answer = r)));
    const email = await screen.findByLabelText("Let's Encrypt email");
    await user.type(email, "x");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(view.waitFor).toHaveBeenCalled());
    view.unmount();
    answer({ status: 0, payload: { settings: withIngress(STORED).settings } } as Notification);
    await new Promise((r) => setTimeout(r, 0));
    expect(toast.success).not.toHaveBeenCalled();
  });
});
