import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { TargetAlertsCard } from "@/components/alerts/target-alerts-card";
import type { Override, Rule } from "@/lib/alerts";
import { readCloudState } from "@/lib/cloud-state";
import { CLOUD_NOTIFIES } from "@/lib/instance";
import { fakeAPI } from "@/test/fake-api";
import { flushPending } from "@/test/flush";
import { connectInstance } from "@/test/instance";

afterEach(() => vi.unstubAllGlobals());

const base = { channel_ids: null, enabled: true, created_at: "2026-10-11T12:00:00Z" };
const rules: Rule[] = [
  { ...base, id: "r1", target_kind: "server", metric: "cpu", threshold: 90, duration_minutes: 10 },
  { ...base, id: "r2", target_kind: "server", metric: "disk", threshold: 90, duration_minutes: 5 },
  { ...base, id: "r3", target_kind: "server", metric: "down", threshold: 0, duration_minutes: 5 },
  { ...base, id: "r4", target_kind: "app", metric: "down", threshold: 0, duration_minutes: 5 },
];
const overrides: Override[] = [
  { rule_id: "r1", server_id: "s1", app_id: "", disabled: false, threshold: 95, duration_minutes: null, channel_ids: null },
  { rule_id: "r2", server_id: "s1", app_id: "", disabled: true, threshold: null, duration_minutes: null, channel_ids: null },
];
const now = () => new Date().toISOString();

function renderCard(props: { appId?: string; targetLabel?: string } = {}) {
  return render(
    <MemoryRouter>
      <TargetAlertsCard serverId="s1" targetLabel={props.targetLabel ?? "prod-1"} appId={props.appId} />
    </MemoryRouter>,
  );
}

describe("TargetAlertsCard", () => {
  it("is a collapsed section that loads nothing until opened", async () => {
    const api = fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-channels": [],
      "/api/v1/alerts/get-active": [],
    });
    renderCard();
    const region = screen.getByRole("region", { name: "Alert rules" });
    const toggle = within(region).getByRole("button", { name: "Alert rules for this server" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(within(region).getByRole("link", { name: "Manage rules" })).toHaveAttribute("href", "/settings/notifications");
    await flushPending();
    expect(api.calls).toHaveLength(0);

    await userEvent.setup({ delay: null }).click(toggle);
    expect(await screen.findAllByTestId("target-rule")).toHaveLength(3);
    expect(api.calls.map((c) => c.path)).toContain("/api/v1/alerts/get-rules");
  });

  it("shows every server rule with its effective setting and marks the ones firing here", async () => {
    fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": overrides,
      "/api/v1/alerts/get-channels": [],
      "/api/v1/alerts/get-active": [
        { rule_id: "r1", target_kind: "server", metric: "cpu", server_id: "s1", app_id: "", since: now(), value: 97, threshold: 95, server_name: "prod-1", app_name: "" },
        { rule_id: "r4", target_kind: "app", metric: "down", server_id: "s1", app_id: "a1", since: now(), value: 0, threshold: 0, server_name: "prod-1", app_name: "x" },
      ],
    });
    renderCard();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this server" }));

    const rows = await screen.findAllByTestId("target-rule");
    expect(rows).toHaveLength(3);
    expect(rows[0]).toHaveTextContent("CPU above 95% for 10 min");
    expect(within(rows[0]).getByText("Adjusted")).toBeInTheDocument();
    expect(await within(rows[0]).findByText("Firing")).toBeInTheDocument();
    expect(within(rows[1]).getByText("Off here")).toBeInTheDocument();
    expect(within(rows[1]).queryByText("Firing")).not.toBeInTheDocument();
    expect(rows[2]).toHaveTextContent("Down for 5 min");
    // The app's alert belongs to the app's section, not the server's.
    expect(within(rows[2]).queryByText("Firing")).not.toBeInTheDocument();
  });

  it("is about the app on an app, and can start open", async () => {
    const api = fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-channels": [],
      "/api/v1/alerts/get-active": [],
    });
    render(
      <MemoryRouter>
        <TargetAlertsCard serverId="s1" appId="a1" targetLabel="nextcloud" defaultOpen />
      </MemoryRouter>,
    );
    expect(screen.getByRole("button", { name: "Alert rules for this app" })).toHaveAttribute("aria-expanded", "true");
    const rows = await screen.findAllByTestId("target-rule");
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("Down for 5 min");
    expect(api.calls.find((c) => c.path === "/api/v1/alerts/get-overrides")?.query).toBe("?server_id=s1&app_id=a1");
  });

  it("says when the organization has no rules for this kind of target", async () => {
    fakeAPI({
      "/api/v1/alerts/get-rules": rules.filter((r) => r.target_kind === "app"),
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-channels": [],
      "/api/v1/alerts/get-active": [],
    });
    render(
      <MemoryRouter>
        <TargetAlertsCard serverId="s1" targetLabel="prod-1" defaultOpen />
      </MemoryRouter>,
    );
    expect(await screen.findByText("No server rules yet.")).toBeInTheDocument();
  });

  it("saves and resets an override for this target", async () => {
    const api = fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": overrides,
      "/api/v1/alerts/get-channels": [{ id: "c1", name: "Ops", enabled: true }],
      "/api/v1/alerts/get-active": [],
      "/api/v1/alerts/save-override": {},
      "/api/v1/alerts/delete-override": null,
    });
    const user = userEvent.setup({ delay: null });
    renderCard();
    await user.click(screen.getByRole("button", { name: "Alert rules for this server" }));

    await user.click(await screen.findByRole("button", { name: "Adjust the “Server down” rule for prod-1" }));
    expect(screen.queryByLabelText(/Above/)).not.toBeInTheDocument();
    await user.type(screen.getByLabelText("For (minutes)"), "15");
    await user.click(screen.getByLabelText("Specific channels"));
    await user.click(screen.getByLabelText("Ops"));
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(api.posted("/api/v1/alerts/save-override")).toEqual([
      { rule_id: "r3", server_id: "s1", app_id: "", disabled: false, threshold: null, duration_minutes: 15, channel_ids: ["c1"] },
    ]);

    await user.click(screen.getByRole("button", { name: "Adjust the “CPU above 90%” rule for prod-1" }));
    expect(screen.getByLabelText(/Above/)).toHaveValue(95);
    await user.click(screen.getByRole("button", { name: "Reset to rule" }));
    expect(api.posted("/api/v1/alerts/delete-override")).toEqual([{ rule_id: "r1", server_id: "s1", app_id: "" }]);
  });

  it("only shows the rules on a connected server, and asks for no channels", async () => {
    connectInstance();
    const api = fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": overrides,
      "/api/v1/alerts/get-active": [
        { rule_id: "r1", target_kind: "server", metric: "cpu", server_id: "s1", app_id: "", since: now(), value: 97, threshold: 95, server_name: "prod-1", app_name: "" },
      ],
    });
    renderCard();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this server" }));
    const rows = await screen.findAllByTestId("target-rule");
    expect(rows[0]).toHaveTextContent("CPU above 95% for 10 min");
    expect(within(rows[0]).getByText("Adjusted")).toBeInTheDocument();
    expect(await within(rows[0]).findByText("Firing")).toBeInTheDocument();
    expect(screen.getByText("Managed in Winterflow cloud.")).toBeInTheDocument();
    expect(screen.getByText(CLOUD_NOTIFIES)).toBeInTheDocument();
    // This server can't tell that it is down itself.
    expect(rows[2]).toHaveTextContent("Down for 5 min");
    expect(within(rows[2]).getByText("Only Winterflow cloud watches for this.")).toBeInTheDocument();
    expect(screen.getAllByText("Only Winterflow cloud watches for this.")).toHaveLength(1);
    // The one button opens the section.
    expect(screen.getAllByRole("button")).toHaveLength(1);
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
    expect(api.calls.map((c) => c.path)).not.toContain("/api/v1/alerts/get-channels");
  });

  it("says nothing of the cloud beside an app's down rule, which is watched here", async () => {
    connectInstance();
    fakeAPI({
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-active": [],
    });
    renderCard({ appId: "a1" });
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this app" }));
    expect(await screen.findByTestId("target-rule")).toHaveTextContent(/^Down for 5 min$/);
  });

  // An empty list may be what the cloud sent, so the server says which it is.
  it.each([
    { sent: false, says: "Winterflow cloud hasn't sent this server's rules yet.", not: "No server rules yet." },
    { sent: true, says: "No server rules yet.", not: "Winterflow cloud hasn't sent this server's rules yet." },
  ])("without rules on a connected server, sent: $sent", async ({ sent, says, not }) => {
    connectInstance();
    fakeAPI({
      "/api/v1/alerts/get-rules": [],
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-active": [],
      "/api/v1/console/get-cloud-state": { state: "connecting", since: now(), reason: "", alert_rules_sent: sent },
    });
    await readCloudState();
    renderCard();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this server" }));
    expect(await screen.findByText(says)).toBeInTheDocument();
    expect(screen.queryByText(not)).not.toBeInTheDocument();
  });

  it("keeps its own text in the cloud, and says nothing of who notifies", async () => {
    fakeAPI({
      "/api/v1/alerts/get-rules": [],
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-channels": [],
      "/api/v1/alerts/get-active": [],
    });
    renderCard();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this server" }));
    expect(await screen.findByText("No server rules yet.")).toBeInTheDocument();
    expect(screen.queryByText(CLOUD_NOTIFIES)).not.toBeInTheDocument();
  });

  it("shows the rules that the cloud sent while it is open", async () => {
    connectInstance();
    const routes: Record<string, unknown> = {
      "/api/v1/alerts/get-rules": rules,
      "/api/v1/alerts/get-overrides": [],
      "/api/v1/alerts/get-active": [],
    };
    fakeAPI(routes);
    renderCard();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: "Alert rules for this server" }));
    expect((await screen.findAllByTestId("target-rule"))[0]).toHaveTextContent("CPU above 90%");
    await flushPending();

    vi.unstubAllGlobals();
    fakeAPI({ ...routes, "/api/v1/alerts/get-rules": [{ ...rules[0], threshold: 70 }] });
    // The list of firing alerts is read again every minute, and now.
    document.dispatchEvent(new Event("visibilitychange"));
    expect(await screen.findByText(/above 70%/)).toBeInTheDocument();
    expect(screen.getAllByTestId("target-rule")).toHaveLength(1);
  });
});
