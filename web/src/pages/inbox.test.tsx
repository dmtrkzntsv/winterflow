import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { dayLabel } from "@/lib/alert-text";
import type { ActiveAlert, AlertEvent } from "@/lib/alerts";
import InboxPage from "@/pages/inbox";
import { fakeAPI } from "@/test/fake-api";
import { connectInstance } from "@/test/instance";

const toastError = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...args: unknown[]) => toastError(...args), success: vi.fn() } }));

// Local times: "today" is Oct 13 at noon in whatever zone the runner uses.
const NOW = new Date(2026, 9, 13, 12, 0);
const at = (day: number, hour: number, minute = 0) => new Date(2026, 9, day, hour, minute).toISOString();
let servers = [
  { id: "s1", name: "homelab" },
  { id: "s2", name: "lab" },
];
vi.mock("@/context/use-servers", () => ({ useServers: () => ({ servers }) }));
const refreshCount = vi.fn();
vi.mock("@/hooks/use-inbox-unread", () => ({ useInboxUnread: () => ({ count: 0, refresh: refreshCount }) }));

const event = (id: string, over: Partial<AlertEvent> = {}): AlertEvent => ({
  id,
  rule_id: "r1",
  server_id: "s1",
  app_id: "",
  server_name: "homelab",
  app_name: "",
  target_kind: "server",
  metric: "cpu",
  kind: "fired",
  value: 93,
  threshold: 90,
  title: "",
  message: "",
  deliveries: [],
  created_at: at(13, 10),
  ...over,
});

const ops = { channel_id: "c1", channel_name: "Ops", ok: true, error: "" };
const mail = { channel_id: "c2", channel_name: "Mail", ok: false, error: "535 auth failed" };
const history: AlertEvent[] = [
  event("e1", { app_id: "a1", app_name: "Website", target_kind: "app", metric: "down", threshold: 0, created_at: at(13, 11, 30), deliveries: [ops] }),
  event("e2", { kind: "resolved", value: 41, created_at: at(13, 11, 15) }),
  event("e3", { created_at: at(12, 22), deliveries: [ops, mail] }),
  event("e4", { kind: "resolved", value: 40, created_at: at(10, 9) }),
];
const firingCPU: ActiveAlert = {
  rule_id: "r9", target_kind: "server", metric: "cpu", server_id: "s1", app_id: "",
  since: at(13, 11, 48), value: 95, threshold: 90, server_name: "homelab", app_name: "",
};

// Two problems of homelab's settings, as the API lists them: no rule, the
// message as title, the severity.
const ingressDown: ActiveAlert = {
  rule_id: "", target_kind: "server", metric: "settings.ingress", server_id: "s1", app_id: "",
  since: at(13, 11, 50), value: 0, threshold: 0, server_name: "homelab", app_name: "",
  problem_id: "ingress.running", severity: "error",
  title: "Ingress isn't running: port 80 or 443 is already taken by another program.",
};
const scanFailed: ActiveAlert = {
  ...ingressDown, metric: "settings.monitoring", since: at(13, 11, 40), problem_id: "monitoring.disk_scan",
  severity: "warning", title: "The last disk scan failed.",
};
const problemEvent = (id: string, over: Partial<AlertEvent> = {}): AlertEvent =>
  event(id, {
    rule_id: "", metric: "settings.ingress", value: 0, threshold: 0, severity: "error",
    title: ingressDown.title, message: ingressDown.title, ...over,
  });

function renderPage(
  {
    events = history,
    active = [firingCPU],
    next = "",
    channels = [{ id: "c1", name: "Ops" }],
    archivedEvents = [],
    url = "/inbox",
    archive = { changed: 1 },
  }: {
    events?: AlertEvent[];
    active?: ActiveAlert[];
    next?: string;
    channels?: unknown[];
    archivedEvents?: AlertEvent[];
    url?: string;
    archive?: unknown;
  } = {},
) {
  const api = fakeAPI({
    "/api/v1/alerts/get-events": (_b: unknown, q: URLSearchParams) =>
      q.get("cursor")
        ? { events: [event("e9", { created_at: at(9, 9) })], next_cursor: "" }
        : q.get("archived") === "true"
          ? { events: archivedEvents, next_cursor: "" }
          : { events, next_cursor: next },
    "/api/v1/alerts/get-active": active,
    "/api/v1/alerts/get-channels": channels,
    "/api/v1/alerts/archive-events": archive,
    "/api/v1/alerts/restore-events": { changed: 1 },
  });
  const view = render(
    <MemoryRouter initialEntries={[url]}>
      <InboxPage />
    </MemoryRouter>,
  );
  return { api, ...view };
}

const lastEventsQuery = (api: ReturnType<typeof fakeAPI>) =>
  api.calls.filter((c) => c.path === "/api/v1/alerts/get-events").at(-1)?.query;

describe("InboxPage", () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: NOW, toFake: ["Date"] });
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    toastError.mockClear();
    servers = [
      { id: "s1", name: "homelab" },
      { id: "s2", name: "lab" },
    ];
  });

  it("is org-wide with a way to the notification settings", async () => {
    renderPage();
    expect(screen.getByRole("heading", { level: 1, name: "Inbox" })).toBeInTheDocument();
    expect(await screen.findByRole("link", { name: /Notification settings/ })).toHaveAttribute(
      "href",
      "/settings/notifications",
    );
    expect(screen.queryByText(/Alerts only show here/)).not.toBeInTheDocument();
  });

  it("without a channel, prompts to add one instead of the header link", async () => {
    renderPage({ channels: [] });
    await screen.findByRole("region", { name: "Today" });
    const hint = await screen.findByText(/Alerts only show here/);
    expect(within(hint).getByRole("link", { name: "Add a notification channel →" })).toHaveAttribute(
      "href",
      "/settings/notifications",
    );
    expect(screen.queryByRole("link", { name: /Notification settings/ })).not.toBeInTheDocument();
    expect(screen.getAllByText(/Alerts only show here/)).toHaveLength(1);
  });

  it("puts the channel prompt in the empty state when there is nothing to list", async () => {
    renderPage({ events: [], active: [], channels: [] });
    await screen.findByText("Nothing in your inbox. You'll see alerts here when something needs attention.");
    expect(await screen.findAllByRole("link", { name: "Add a notification channel →" })).toHaveLength(1);
    expect(screen.queryByRole("link", { name: /Notification settings/ })).not.toBeInTheDocument();
  });

  it("pins what is firing now above the history", async () => {
    renderPage();
    const firing = await screen.findByRole("region", { name: "Firing now" });
    const row = within(firing).getByTestId("firing-row");
    expect(within(row).getByRole("link", { name: "homelab CPU above 90%" })).toHaveAttribute("href", "/server/s1/monitoring");
    expect(within(row).getByRole("img", { name: "Firing" })).toBeInTheDocument();
    // The title names the server: the line under it doesn't again.
    expect(row).toHaveTextContent(/above 90%for 12 min$/);
    const today = await screen.findByRole("region", { name: "Today" });
    expect(firing.compareDocumentPosition(today) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("groups the history by day in plain words, with delivery notes", async () => {
    renderPage();
    const today = await screen.findByRole("region", { name: "Today" });
    const rows = within(today).getAllByTestId("event-row");
    expect(rows).toHaveLength(2);

    expect(within(rows[0]).getByRole("link", { name: "Website is down" })).toHaveAttribute("href", "/server/s1/app/a1?tab=metrics");
    // The title names the app, the line under it the server, once.
    expect(rows[0]).toHaveTextContent("Website is downhomelab · ");
    expect(rows[0]).toHaveTextContent("Sent to Ops");
    expect(within(rows[0]).getByRole("img", { name: "Fired" })).toBeInTheDocument();

    expect(within(rows[1]).getByRole("link", { name: "homelab CPU back to 41%" })).toHaveAttribute("href", "/server/s1/monitoring");
    expect(within(rows[1]).getByRole("img", { name: "Resolved" })).toBeInTheDocument();
    expect(rows[1]).not.toHaveTextContent("homelab ·");
    // Sent nowhere: the row says nothing about it.
    expect(rows[1]).not.toHaveTextContent("Only in the Inbox");

    const yesterday = screen.getByRole("region", { name: "Yesterday" });
    const failed = within(yesterday).getByText("Sent to Ops · Couldn't send to Mail");
    expect(failed).toHaveAttribute("title", "Mail: 535 auth failed");
    // On a phone it goes under the title, which keeps the row's width.
    expect(failed.parentElement).toHaveClass("row-start-2");
    // The reason is text on the row, not only a tooltip; the note is in the
    // normal muted colour with a red dot, never small red text.
    expect(within(yesterday).getByText("Mail: 535 auth failed")).toBeVisible();
    expect(failed).toHaveClass("text-muted-foreground");
    expect(failed.className).not.toMatch(/status-bad/);
    expect(failed.querySelector('[data-tone="bad"]')).not.toBeNull();
    expect(screen.getByRole("region", { name: dayLabel(at(10, 9), NOW.getTime()) })).toBeInTheDocument();
    // No notification emoji or operators anywhere.
    expect(document.body).not.toHaveTextContent(/🔥|✅|>/);
  });

  it("filters by All / Firing / Resolved and by server", async () => {
    const { api } = renderPage();
    await screen.findByRole("region", { name: "Firing now" });
    const user = userEvent.setup();

    await user.click(screen.getByRole("radio", { name: "Firing" }));
    expect(lastEventsQuery(api)).toBe("?kind=fired");
    // In dark mode the picked segment is lighter than its track, not sunk.
    expect(screen.getByRole("radio", { name: "Firing" }).className).toContain("dark:data-[state=on]:bg-foreground/15");
    expect(screen.getByRole("region", { name: "Firing now" })).toBeInTheDocument();

    await user.click(screen.getByRole("radio", { name: "Resolved" }));
    expect(lastEventsQuery(api)).toBe("?kind=resolved");
    expect(screen.queryByRole("region", { name: "Firing now" })).not.toBeInTheDocument();

    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "lab" }));
    expect(lastEventsQuery(api)).toBe("?kind=resolved&server_id=s2");
    expect(api.calls.filter((c) => c.path === "/api/v1/alerts/get-active").at(-1)?.query).toBe("?server_id=s2");

    await user.click(screen.getByRole("radio", { name: "All" }));
    expect(lastEventsQuery(api)).toBe("?server_id=s2");
  });

  it("offers the server filter only with two servers or more", async () => {
    servers = [{ id: "s1", name: "homelab" }];
    renderPage();
    await screen.findByRole("region", { name: "Today" });
    expect(screen.queryByRole("combobox", { name: "Server" })).not.toBeInTheDocument();
  });

  it("reads a removed server as all servers", async () => {
    const { api, rerender } = renderPage();
    const user = userEvent.setup();
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "lab" }));
    expect(lastEventsQuery(api)).toBe("?server_id=s2");

    servers = [{ id: "s1", name: "homelab" }];
    rerender(
      <MemoryRouter>
        <InboxPage />
      </MemoryRouter>,
    );
    await vi.waitFor(() => expect(lastEventsQuery(api)).toBe(""));
  });

  it("loads more of the history", async () => {
    const { api } = renderPage({ next: "c1" });
    await screen.findByRole("region", { name: "Today" });
    await userEvent.setup().click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByRole("region", { name: dayLabel(at(9, 9), NOW.getTime()) })).toBeInTheDocument();
    expect(lastEventsQuery(api)).toBe("?cursor=c1");
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();
  });

  it("says what each filter has nothing of", async () => {
    renderPage({ events: [], active: [] });
    expect(
      await screen.findByText("Nothing in your inbox. You'll see alerts here when something needs attention."),
    ).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("radio", { name: "Firing" }));
    expect(await screen.findByText("Nothing is firing right now.")).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: "Resolved" }));
    expect(await screen.findByText("No resolved alerts in your inbox.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Archive all" })).not.toBeInTheDocument();
  });

  it("archives an item with one click and reads the list and the badge again", async () => {
    const { api } = renderPage();
    const today = await screen.findByRole("region", { name: "Today" });
    const user = userEvent.setup();
    await user.click(within(within(today).getAllByTestId("event-row")[0]).getByRole("button", { name: "Archive" }));
    expect(api.posted("/api/v1/alerts/archive-events")).toEqual([{ ids: ["e1"] }]);
    // The list is read again (the fake still has it: the server's word wins).
    await vi.waitFor(() => expect(lastEventsQuery(api)).toBe("?limit=50"));
    expect(refreshCount).toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
  });

  it("says when an archive failed", async () => {
    renderPage({ archive: () => new Error("boom") });
    const today = await screen.findByRole("region", { name: "Today" });
    await userEvent
      .setup()
      .click(within(within(today).getAllByTestId("event-row")[0]).getByRole("button", { name: "Archive" }));
    await vi.waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(toastError.mock.calls[0][0]).toBe("Could not archive the item");
    // The item stays listed.
    expect(within(today).getAllByTestId("event-row")).toHaveLength(2);
  });

  it("archives everything the filters show, up to the newest item, after a confirmation", async () => {
    const { api } = renderPage();
    await screen.findByRole("region", { name: "Today" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("radio", { name: "Firing" }));
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "lab" }));
    await screen.findByRole("region", { name: "Today" });
    await user.click(screen.getByRole("button", { name: "Archive all" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Every firing in your inbox from this server moves to Archived");
    await user.click(within(dialog).getByRole("button", { name: "Archive all" }));
    await vi.waitFor(() =>
      expect(api.posted("/api/v1/alerts/archive-events")).toEqual([
        { all: true, up_to: history[0].created_at, up_to_id: "e1", server_id: "s2", kind: "fired" },
      ]),
    );
  });

  it("lists the archived items on their own tab, each with Restore, without what is firing", async () => {
    const { api } = renderPage({
      url: "/inbox?show=archived",
      archivedEvents: [event("a1", { created_at: at(13, 10), archived_at: at(13, 11) })],
    });
    const today = await screen.findByRole("region", { name: "Today" });
    expect(screen.getByRole("tab", { name: "Archived" })).toHaveAttribute("aria-selected", "true");
    expect(lastEventsQuery(api)).toBe("?archived=true");
    expect(screen.queryByRole("region", { name: "Firing now" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Archive all" })).not.toBeInTheDocument();
    const row = within(today).getByTestId("event-row");
    await userEvent.setup().click(within(row).getByRole("button", { name: "Restore" }));
    expect(api.posted("/api/v1/alerts/restore-events")).toEqual([{ ids: ["a1"] }]);
  });

  it("says when nothing is archived", async () => {
    renderPage({ url: "/inbox?show=archived", events: [], active: [] });
    expect(await screen.findByText("Nothing archived. Archive an item once it is handled.")).toBeInTheDocument();
  });

  it("lists two problems of one server", async () => {
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    renderPage({ active: [firingCPU, ingressDown, scanFailed] });
    const firing = await screen.findByRole("region", { name: "Firing now" });
    const rows = within(firing).getAllByTestId("firing-row");
    expect(rows).toHaveLength(3);
    expect(rows[1]).toHaveTextContent(ingressDown.title!);
    expect(rows[2]).toHaveTextContent("The last disk scan failed.");
    // The message doesn't name the server: the line under it does, with how long.
    expect(rows[1]).toHaveTextContent(/homelab · Ingress · for 10 min$/);
    expect(rows[2]).toHaveTextContent(/homelab · Monitoring · for 20 min$/);
    expect(within(rows[1]).getByRole("img", { name: "Error" })).toHaveClass("text-status-bad");
    expect(within(rows[2]).getByRole("img", { name: "Warning" })).toHaveClass("text-status-warn");
    // Each row has a key of its own (the rule id is empty for both).
    expect(errors.mock.calls.flat().join(" ")).not.toMatch(/same key/);
    errors.mockRestore();
  });

  it("opens the settings page", async () => {
    renderPage({
      active: [ingressDown, scanFailed],
      events: [problemEvent("p1", { created_at: at(13, 11, 50) }), problemEvent("p2", { metric: "settings.backups", created_at: at(13, 11, 45) })],
    });
    const firing = await screen.findByRole("region", { name: "Firing now" });
    expect(within(firing).getByRole("link", { name: ingressDown.title })).toHaveAttribute("href", "/server/s1/settings/domains");
    expect(within(firing).getByRole("link", { name: "The last disk scan failed." })).toHaveAttribute("href", "/server/s1/settings/agent");
    const today = await screen.findByRole("region", { name: "Today" });
    const rows = within(today).getAllByTestId("event-row");
    expect(within(rows[0]).getByRole("link")).toHaveAttribute("href", "/server/s1/settings/domains");
    expect(within(rows[1]).getByRole("link")).toHaveAttribute("href", "/server/s1/settings/agent");
  });

  it("resolved problem reads as resolved", async () => {
    renderPage({
      active: [],
      events: [
        problemEvent("p2", { kind: "resolved", created_at: at(13, 11, 55) }),
        problemEvent("p1", { severity: "warning", created_at: at(13, 11, 50) }),
      ],
    });
    const today = await screen.findByRole("region", { name: "Today" });
    const [resolved, started] = within(today).getAllByTestId("event-row");
    expect(within(resolved).getByRole("link", { name: `Resolved: ${ingressDown.title}` })).toBeInTheDocument();
    expect(within(resolved).getByRole("img", { name: "Resolved" })).toHaveClass("text-status-ok");
    expect(resolved).toHaveTextContent("homelab · Ingress · ");
    // The start of a warning: its own amber mark.
    expect(within(started).getByRole("link", { name: ingressDown.title })).toBeInTheDocument();
    expect(within(started).getByRole("img", { name: "Warning" })).toHaveClass("text-status-warn");
  });

  it("on a connected server archives here, and says who sends the notifications", async () => {
    connectInstance();
    servers = [{ id: "s1", name: "homelab" }];
    const user = userEvent.setup({ delay: null });
    const { api } = renderPage({ events: [history[1]], channels: [] });
    expect(
      screen.getByText("Winterflow cloud sends the notifications. While it can't be reached, alerts only show here."),
    ).toBeInTheDocument();
    expect(await screen.findByRole("region", { name: "Firing now" })).toBeInTheDocument();
    await user.click(await screen.findByRole("button", { name: "Archive" }));
    expect(api.posted("/api/v1/alerts/archive-events")).toEqual([{ ids: ["e2"] }]);
    expect(screen.queryByText(/every server|notification channel|Notification settings/)).not.toBeInTheDocument();
    expect(api.calls.map((c) => c.path)).not.toContain("/api/v1/alerts/get-channels");
  });

  it("on a connected server says that the cloud's Inbox is another one", async () => {
    connectInstance();
    const user = userEvent.setup({ delay: null });
    renderPage();
    await user.click(await screen.findByRole("button", { name: "Archive all" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("The Inbox in Winterflow cloud stays as it is.");
    expect(dialog).not.toHaveTextContent("organization");
  });
});
