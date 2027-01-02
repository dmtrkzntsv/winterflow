import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  NotificationsContext,
  WaitTimeoutError,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import { DELIVERY_FAILED, type HistoryRun, type Run } from "@/lib/app-commands";
import RunsPage from "@/pages/runs";
import { flushPending } from "@/test/flush";

type FakeServer = { id: string; name: string; disconnectedAt?: string; features?: Record<string, boolean> };
const FULL = { exec: true, exec_env: true };
const ALPHA: FakeServer = { id: "s1", name: "Alpha", features: FULL };
const BETA: FakeServer = { id: "s2", name: "Beta", features: FULL };
const GAMMA: FakeServer = { id: "s3", name: "Gamma", features: { exec: true } };

const servers = vi.hoisted(() => ({
  list: [] as { id: string; name: string; disconnectedAt?: string; features?: Record<string, boolean> }[],
  status: {} as Record<string, string>,
}));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ servers: servers.list, statusByServer: servers.status, loaded: true }),
}));

// waitFor answers a request id from results; anything else never answers.
const results: Record<string, () => Promise<Notification>> = {};
const waitFor_ = vi.fn((ref: string) => (results[ref] ? results[ref]() : new Promise<Notification>(() => {})));
let handlers: NotificationHandler[] = [];
const notifications = {
  connected: true,
  subscribe: (h: NotificationHandler) => {
    handlers.push(h);
    return () => (handlers = handlers.filter((x) => x !== h));
  },
  waitFor: waitFor_,
} as unknown as NotificationsContextValue;
const emit = (n: Notification) => act(() => handlers.forEach((h) => h(n)));
const ok = (payload: unknown) => () => Promise.resolve({ status: 0, payload } as Notification);

const live = { status: "running" as const, exit_code: null, ended_at: null };
const stored = (over: Partial<HistoryRun>): HistoryRun => ({
  run_id: "run-0001-aaaa",
  server_id: "s1",
  app_id: "a1",
  service: "app",
  command: "",
  argv: ["php", "occ", "status"],
  status: "exited",
  exit_code: 0,
  started_at: "2026-12-14T10:00:00Z",
  ended_at: "2026-12-14T10:00:01Z",
  timeout_seconds: 300,
  output_bytes: 0,
  truncated: false,
  output_lost: false,
  started_by: "ui:ana@example.com",
  ...over,
});

// store is what get-history pages through: 50 runs a page, whatever limit
// is asked for, so a list of 60 takes two pages.
let store: HistoryRun[] = [];
const PAGE = 50;
function historyPage(q: URLSearchParams) {
  const rows = store.filter(
    (r) =>
      (!q.get("server_id") || r.server_id === q.get("server_id")) &&
      (!q.get("app_id") || r.app_id === q.get("app_id")) &&
      (r.status === "running" || r.status === "starting") === (q.get("live") === "true"),
  );
  const from = Number(q.get("cursor") || 0);
  return { runs: rows.slice(from, from + PAGE), next_cursor: from + PAGE < rows.length ? String(from + PAGE) : "" };
}

const APPS: Record<string, { id: string; name: string }[]> = {
  s1: [
    { id: "a1", name: "Shop" },
    { id: "a2", name: "Blog" },
  ],
  s2: [{ id: "b1", name: "Nextcloud" }],
  s3: [{ id: "c1", name: "Wiki" }],
};

type Call = { path: string; query: URLSearchParams; body: Record<string, unknown> | undefined };
let calls: Call[] = [];
type Handler = (q: URLSearchParams, body: Record<string, unknown> | undefined) => unknown;
let routes: Record<string, Handler> = {};
const defaultRoutes = (): Record<string, Handler> => ({
  "/api/v1/app/exec/get-history": (q) => historyPage(q),
  "/api/v1/app/get-apps": (q) => ({ apps: APPS[q.get("server_id") ?? ""] ?? [] }),
  "/api/v1/app/exec/stop-run": (_, b) => ({ request_id: `stop:${b?.server_id}:${b?.app_id}:${b?.run_id}` }),
  "/api/v1/app/exec/get-runs": (q) => ({ request_id: `runs:${q.get("server_id")}:${q.get("app_id")}` }),
  "/api/v1/app/exec/get-run": (_, b) => ({ request_id: `get:${b?.server_id}:${b?.run_id}` }),
});

beforeEach(() => {
  servers.list = [ALPHA, BETA];
  servers.status = { s1: "online", s2: "online", s3: "online" };
  store = [];
  calls = [];
  handlers = [];
  for (const k of Object.keys(results)) delete results[k];
  waitFor_.mockClear();
  routes = defaultRoutes();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const u = new URL(url, "http://x");
      const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
      calls.push({ path: u.pathname, query: u.searchParams, body });
      const h = routes[u.pathname];
      if (!h) return new Response(JSON.stringify({ success: false, message: "no route" }), { status: 404 });
      const value = await h(u.searchParams, body);
      if (value instanceof Error) return new Response(JSON.stringify({ success: false, message: value.message }), { status: 400 });
      return new Response(JSON.stringify({ success: true, data: value }));
    }),
  );
});
afterEach(() => vi.unstubAllGlobals());

function Where() {
  const { pathname, search } = useLocation();
  return <span data-testid="at">{pathname + search}</span>;
}

function renderAt(url = "/runs") {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <NotificationsContext.Provider value={notifications}>
        <Routes>
          <Route
            path="/runs"
            element={
              <>
                <RunsPage />
                <Where />
              </>
            }
          />
        </Routes>
      </NotificationsContext.Provider>
    </MemoryRouter>,
  );
}

const at = () => screen.getByTestId("at").textContent;
const rowOf = (r: Pick<HistoryRun, "server_id" | "app_id" | "run_id">) => screen.getByTestId(`run-${r.server_id}-${r.app_id}-${r.run_id}`);
const historyCalls = () => calls.filter((c) => c.path === "/api/v1/app/exec/get-history");
const section = (name: string) => screen.getByRole("region", { name });

describe("RunsPage", () => {
  it("lists the running commands above the earlier ones, with the app and the server", async () => {
    const running = stored({ run_id: "run-live-0001", server_id: "s2", app_id: "b1", argv: ["mytool", "import", "--all"], ...live });
    const done = stored({ run_id: "run-done-0001", command: "migrate", argv: null, started_by: "mcp:Claude Code", started_by_user: "ana@example.com" });
    store = [running, done];
    renderAt();

    expect(await screen.findByText("mytool import --all")).toBeInTheDocument();
    const runningRow = within(section("Running")).getByTestId("run-s2-b1-run-live-0001");
    expect(within(runningRow).getByRole("button", { name: "Stop mytool import --all" })).toBeInTheDocument();
    expect(within(runningRow).getByRole("link", { name: "Nextcloud" })).toHaveAttribute("href", "/server/s2/app/b1?tab=commands");
    expect(runningRow).toHaveTextContent("Beta");

    const doneRow = await within(section("Earlier")).findByTestId("run-s1-a1-run-done-0001");
    expect(doneRow).toHaveTextContent("migrate");
    expect(doneRow).toHaveTextContent("Exit 0");
    expect(doneRow).toHaveTextContent("ana@example.com via Claude Code");
    expect(within(doneRow).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
    expect(within(doneRow).getByRole("link", { name: "Shop" })).toHaveAttribute("href", "/server/s1/app/a1?tab=commands");

    // Running comes first on the page.
    expect(section("Running").compareDocumentPosition(section("Earlier")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // Every read is for all servers and apps, live and ended apart.
    expect(historyCalls().map((c) => [c.query.get("server_id"), c.query.get("app_id"), c.query.get("live")])).toEqual(
      expect.arrayContaining([
        [null, null, "true"],
        [null, null, "false"],
      ]),
    );
  });

  it("names no server with only one", async () => {
    servers.list = [ALPHA];
    store = [stored({ run_id: "run-done-0001" })];
    renderAt();
    const row = await screen.findByTestId("run-s1-a1-run-done-0001");
    expect(row).not.toHaveTextContent("Alpha");
    expect(screen.queryByRole("combobox", { name: "Server" })).not.toBeInTheDocument();
  });

  it("says so when no command has run", async () => {
    renderAt();
    expect(await screen.findByText("No commands have run yet")).toBeInTheDocument();
  });

  it("stops the run of the row clicked when two servers hold the same run id", async () => {
    const one = stored({ run_id: "same-run-0001", server_id: "s1", app_id: "a1", argv: ["sleep", "100"], ...live });
    const two = stored({ run_id: "same-run-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "100"], ...live });
    store = [one, two];
    let answer: (n: Notification) => void = () => {};
    results["stop:s2:b1:same-run-0001"] = () => new Promise((r) => (answer = r));
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s2-b1-same-run-0001");
    await user.click(within(rowOf(two)).getByRole("button", { name: "Stop sleep 100" }));
    const stops = calls.filter((c) => c.path === "/api/v1/app/exec/stop-run");
    expect(stops.map((c) => c.body)).toEqual([{ server_id: "s2", app_id: "b1", run_id: "same-run-0001" }]);
    expect(within(rowOf(two)).getByRole("button", { name: "Stopping sleep 100" })).toBeDisabled();
    expect(within(rowOf(one)).getByRole("button", { name: "Stop sleep 100" })).toBeEnabled();

    // The agent's answer ends that row only.
    await act(async () => answer({ status: 0, payload: { ...two, status: "stopped", ended_at: "2026-12-14T10:01:00Z" } as Run } as Notification));
    await waitFor(() => expect(rowOf(two)).toHaveTextContent("Stopped"));
    expect(within(rowOf(two)).queryByRole("button", { name: /Stop/ })).not.toBeInTheDocument();
    expect(within(rowOf(one)).getByRole("button", { name: "Stop sleep 100" })).toBeEnabled();
  });

  it("handles a stop's answers as the Commands tab does: still alive, and no answer yet", async () => {
    const a = stored({ run_id: "run-alive-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "1"], ...live });
    const b = stored({ run_id: "run-slow-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "2"], ...live });
    store = [a, b];
    results["stop:s2:b1:run-alive-0001"] = () => Promise.resolve({ status: 1, error: "the command is still running" } as Notification);
    results["stop:s2:b1:run-slow-0001"] = () => Promise.reject(new WaitTimeoutError());
    results["runs:s2:b1"] = ok({ runs: [b], limits: {}, running_app: 1, running_server: 1 });
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s2-b1-run-alive-0001");
    await user.click(within(rowOf(a)).getByRole("button", { name: "Stop sleep 1" }));
    expect(await within(rowOf(a)).findByText(/the command is still running/)).toBeInTheDocument();
    expect(within(rowOf(a)).getByRole("button", { name: "Stop sleep 1" })).toBeEnabled();

    await user.click(within(rowOf(b)).getByRole("button", { name: "Stop sleep 2" }));
    expect(await within(rowOf(b)).findByText(/^No answer from the server: the stop may still be under way\.$/)).toBeInTheDocument();
    expect(rowOf(b)).not.toHaveTextContent("Couldn't stop");

    // A hub that could not hand the stop over: it may have arrived.
    results["stop:s2:b1:run-slow-0001"] = () => Promise.resolve({ status: 1, error: DELIVERY_FAILED } as Notification);
    results["runs:s2:b1"] = ok({ runs: [{ ...b, status: "stopped", ended_at: b.started_at }], limits: {}, running_app: 0, running_server: 0 });
    await user.click(within(rowOf(b)).getByRole("button", { name: "Stop sleep 2" }));
    await waitFor(() => expect(rowOf(b)).toHaveTextContent("Stopped"));
    expect(rowOf(b)).not.toHaveTextContent("Couldn't stop");
    // The agent's run list is asked for the run's own server and app.
    expect(calls.find((c) => c.path === "/api/v1/app/exec/get-runs")?.query.toString()).toBe("server_id=s2&app_id=b1");
  });

  it("drops a stop's note once the run reads ended", async () => {
    const b = stored({ run_id: "run-slow-0002", server_id: "s2", app_id: "b1", argv: ["sleep", "2"], ...live });
    store = [b];
    results["stop:s2:b1:run-slow-0002"] = () => Promise.reject(new WaitTimeoutError());
    results["runs:s2:b1"] = ok({ runs: [b], limits: {}, running_app: 1, running_server: 1 });
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s2-b1-run-slow-0002");
    await user.click(within(rowOf(b)).getByRole("button", { name: "Stop sleep 2" }));
    expect(await within(rowOf(b)).findByText(/the stop may still be under way/)).toBeInTheDocument();

    // The stop went through after all: the history has the run as ended.
    store = [{ ...b, status: "stopped", exit_code: null, ended_at: "2026-12-14T10:01:00Z" }];
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    await waitFor(() => expect(within(section("Earlier")).getByTestId("run-s2-b1-run-slow-0002")).toHaveTextContent("Stopped"));
    expect(rowOf(b)).not.toHaveTextContent("the stop may still be under way");
  });

  it("opens an ended run by its ended record when a read had it live with as much output", async () => {
    const r = stored({ run_id: "run-tie-0001", argv: ["sleep", "6"], output_bytes: 9, ...live });
    store = [r];
    results["get:s1:run-tie-0001"] = ok({ run: r, output: "line one\n", next_offset: 9, dropped_bytes: 0 });
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s1-a1-run-tie-0001");
    await user.click(within(rowOf(r)).getByRole("button", { name: "View sleep 6" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(await within(panel).findByText(/line one/)).toBeInTheDocument();
    await user.click(within(panel).getByRole("button", { name: /Close/ }));

    // It ended with no more output; the panel's reads no longer answer.
    store = [{ ...r, status: "exited", exit_code: 0, ended_at: "2026-12-14T10:01:00Z" }];
    delete results["get:s1:run-tie-0001"];
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    const row = await within(await screen.findByRole("region", { name: "Earlier" })).findByTestId("run-s1-a1-run-tie-0001");
    await user.click(within(row).getByRole("button", { name: "View sleep 6" }));
    const again = await screen.findByRole("region", { name: "Run output" });
    expect(within(again).getByText(/^Exit 0/)).toBeInTheDocument();
    expect(within(again).queryByRole("button", { name: "Stop" })).not.toBeInTheDocument();
  });

  it("says a stop of unknown outcome could not be confirmed when the run list can't be read", async () => {
    const c = stored({ run_id: "run-lost-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "3"], ...live });
    store = [c];
    results["stop:s2:b1:run-lost-0001"] = () => Promise.reject(new WaitTimeoutError());
    results["runs:s2:b1"] = () => Promise.reject(new Error("the server's agent did not answer"));
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s2-b1-run-lost-0001");
    await user.click(within(rowOf(c)).getByRole("button", { name: "Stop sleep 3" }));
    expect(await within(rowOf(c)).findByText(/^The stop could not be confirmed: check the run again\.$/)).toBeInTheDocument();
    expect(rowOf(c)).not.toHaveTextContent("Couldn't stop");
    expect(within(rowOf(c)).getByRole("button", { name: "Stop sleep 3" })).toBeEnabled();
  });

  it("takes its filters from the URL and puts them back", async () => {
    store = [stored({ run_id: "run-b1-0001", server_id: "s2", app_id: "b1" }), stored({ run_id: "run-a1-0001" })];
    renderAt("/runs?server=s2&app=b1");
    const user = userEvent.setup();

    expect(await screen.findByTestId("run-s2-b1-run-b1-0001")).toBeInTheDocument();
    expect(screen.queryByTestId("run-s1-a1-run-a1-0001")).not.toBeInTheDocument();
    expect(historyCalls().every((c) => c.query.get("server_id") === "s2" && c.query.get("app_id") === "b1")).toBe(true);
    expect(screen.getByRole("combobox", { name: "Server" })).toHaveTextContent("Beta");
    await waitFor(() => expect(screen.getByRole("combobox", { name: "App" })).toHaveTextContent("Nextcloud"));

    // Another server clears the app; its apps are read for the app list.
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "Alpha" }));
    expect(at()).toBe("/runs?server=s1");
    expect(await screen.findByTestId("run-s1-a1-run-a1-0001")).toBeInTheDocument();
    expect(calls.some((c) => c.path === "/api/v1/app/get-apps" && c.query.get("server_id") === "s1")).toBe(true);

    await user.click(screen.getByRole("combobox", { name: "App" }));
    await user.click(await screen.findByRole("option", { name: "Shop" }));
    expect(at()).toBe("/runs?server=s1&app=a1");

    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "All servers" }));
    expect(at()).toBe("/runs");
  });

  it("loads more once per click, and a refresh keeps the pages loaded", async () => {
    servers.list = [ALPHA];
    store = Array.from({ length: 60 }, (_, i) => stored({ run_id: `run-${String(i).padStart(4, "0")}-done` }));
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s1-a1-run-0049-done");
    const earlier = () => within(section("Earlier")).getAllByRole("listitem");
    expect(earlier()).toHaveLength(50);
    await user.dblClick(screen.getByRole("button", { name: "Load more" }));
    await screen.findByTestId("run-s1-a1-run-0059-done");
    expect(earlier()).toHaveLength(60);
    expect(historyCalls().filter((c) => c.query.get("cursor") === "50")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();

    // A new run ended: the refresh puts it first and keeps the rest.
    store = [stored({ run_id: "run-newest-done" }), ...store];
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    await screen.findByTestId("run-s1-a1-run-newest-done");
    expect(earlier()).toHaveLength(61);
    expect(earlier()[0]).toBe(screen.getByTestId("run-s1-a1-run-newest-done"));
    expect(screen.getByTestId("run-s1-a1-run-0059-done")).toBeInTheDocument();
  });

  it("shows every live run with Stop, all pages read, and drops one that ended at the next refresh", async () => {
    servers.list = [ALPHA];
    store = Array.from({ length: 60 }, (_, i) => stored({ run_id: `run-${String(i).padStart(4, "0")}-live`, argv: ["job", String(i)], ...live }));
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s1-a1-run-0059-live");
    const running = () => within(section("Running")).getAllByRole("listitem");
    expect(running()).toHaveLength(60);
    expect(within(section("Running")).getAllByRole("button", { name: /^Stop job/ })).toHaveLength(60);
    expect(historyCalls().some((c) => c.query.get("live") === "true" && c.query.get("cursor") === "50")).toBe(true);

    // Run 55, on the second page, ended.
    store = store.map((r) => (r.run_id === "run-0055-live" ? { ...r, status: "exited", exit_code: 0, ended_at: "2026-12-14T10:05:00Z" } : r));
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    await waitFor(() => expect(running()).toHaveLength(59));
    expect(within(section("Running")).queryByTestId("run-s1-a1-run-0055-live")).not.toBeInTheDocument();
    expect(within(section("Earlier")).getByTestId("run-s1-a1-run-0055-live")).toBeInTheDocument();
  });

  it("keeps a long run that ended on the page when more than a page of runs started after it", async () => {
    servers.list = [ALPHA];
    const ended = Array.from({ length: 60 }, (_, i) => stored({ run_id: `run-${String(i).padStart(4, "0")}-done` }));
    const long = stored({ run_id: "run-long-0001", argv: ["backup", "all"], ...live });
    store = [long, ...ended];
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s1-a1-run-long-0001");
    await user.click(screen.getByRole("button", { name: "Load more" }));
    await screen.findByTestId("run-s1-a1-run-0059-done");

    // It ended; by its start it sorts after 55 newer runs.
    const done = { ...long, status: "exited" as const, exit_code: 0, ended_at: "2026-12-14T11:00:00Z" };
    store = [...ended.slice(0, 55), done, ...ended.slice(55)];
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    await waitFor(() => expect(screen.queryByRole("region", { name: "Running" })).not.toBeInTheDocument());
    expect(within(section("Earlier")).getByTestId("run-s1-a1-run-long-0001")).toBeInTheDocument();
    expect(within(section("Earlier")).getAllByRole("listitem")).toHaveLength(61);
  });

  it("drops an answer for filters that changed meanwhile", async () => {
    let late: (v: unknown) => void = () => {};
    routes["/api/v1/app/exec/get-history"] = (q) =>
      q.get("server_id") === "s1" ? new Promise((r) => (late = r)) : historyPage(q);
    let lateApps: (v: unknown) => void = () => {};
    routes["/api/v1/app/get-apps"] = (q) => (q.get("server_id") === "s1" ? new Promise((r) => (lateApps = r)) : { apps: APPS[q.get("server_id") ?? ""] });
    store = [stored({ run_id: "run-b1-0001", server_id: "s2", app_id: "b1" })];
    renderAt("/runs?server=s1");
    const user = userEvent.setup();

    await waitFor(() => expect(historyCalls().length).toBeGreaterThan(0));
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "Beta" }));
    expect(await screen.findByTestId("run-s2-b1-run-b1-0001")).toBeInTheDocument();

    await act(async () => {
      late({ runs: [stored({ run_id: "run-old-filter", status: "exited" })], next_cursor: "" });
      lateApps({ apps: [{ id: "zz", name: "Stale" }] });
    });
    await flushPending();
    expect(screen.queryByTestId("run-s1-a1-run-old-filter")).not.toBeInTheDocument();
    await user.click(screen.getByRole("combobox", { name: "App" }));
    expect(await screen.findByRole("option", { name: "Nextcloud" })).toBeInTheDocument();
    expect(screen.queryByRole("option", { name: "Stale" })).not.toBeInTheDocument();
  });

  it("shows a live run on an offline server without Stop, and its output can't be read", async () => {
    servers.status = { s1: "online", s2: "offline" };
    store = [stored({ run_id: "run-off-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "9"], ...live })];
    renderAt();
    const user = userEvent.setup();

    const row = await screen.findByTestId("run-s2-b1-run-off-0001");
    expect(row).toHaveTextContent("Running when the server went offline");
    expect(within(row).queryByRole("button", { name: /Stop/ })).not.toBeInTheDocument();

    await user.click(within(row).getByRole("button", { name: "View sleep 9" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(panel).toHaveTextContent("The server is offline, so the output can't be read");
    expect(calls.some((c) => c.path === "/api/v1/app/exec/get-run")).toBe(false);
  });

  it("keeps a disconnected server's runs, without Stop, its output or a word on updating its agent", async () => {
    servers.status = { s1: "online" };
    servers.list = [ALPHA, { ...BETA, disconnectedAt: "2027-01-01T10:00:00Z" }, { ...GAMMA, disconnectedAt: "2027-01-01T10:00:00Z" }];
    store = [stored({ run_id: "run-off-0001", server_id: "s2", app_id: "b1", argv: ["sleep", "9"], ...live })];
    renderAt();
    const user = userEvent.setup();
    const row = await screen.findByTestId("run-s2-b1-run-off-0001");
    expect(row).toHaveTextContent("Running when the server was disconnected");
    expect(within(row).queryByRole("button", { name: /Stop/ })).not.toBeInTheDocument();
    expect(screen.queryByText(/Update the/)).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View sleep 9" }));
    expect(await screen.findByRole("region", { name: "Run output" })).toHaveTextContent("The server is disconnected, so the output can't be read");
  });

  it("opens a run's output under its row, read from the run's own server", async () => {
    const a = stored({ run_id: "same-run-0002", server_id: "s1", app_id: "a1", argv: ["echo", "a"] });
    const b = stored({ run_id: "same-run-0002", server_id: "s2", app_id: "b1", argv: ["echo", "b"] });
    store = [a, b];
    results["get:s2:same-run-0002"] = ok({ run: b, output: "hello from beta\n", next_offset: 16, dropped_bytes: 0 });
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s2-b1-same-run-0002");
    await user.click(within(rowOf(b)).getByRole("button", { name: "View echo b" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(rowOf(b).nextElementSibling).toContainElement(panel);
    expect(await within(panel).findByText(/hello from beta/)).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/v1/app/exec/get-run")?.body).toMatchObject({ server_id: "s2", app_id: "b1", run_id: "same-run-0002" });

    // Other filters close it.
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "Alpha" }));
    await screen.findByTestId("run-s1-a1-same-run-0002");
    expect(screen.queryByRole("region", { name: "Run output" })).not.toBeInTheDocument();

    // The first filters again do not open it again.
    await user.click(screen.getByRole("combobox", { name: "Server" }));
    await user.click(await screen.findByRole("option", { name: "All servers" }));
    await screen.findByTestId("run-s2-b1-same-run-0002");
    expect(screen.queryByRole("region", { name: "Run output" })).not.toBeInTheDocument();
  });

  it("keeps an open run's panel where it is when the run ends", async () => {
    const r = stored({ run_id: "run-end-0001", argv: ["sleep", "5"], output_bytes: 9, ...live });
    store = [r];
    results["get:s1:run-end-0001"] = ok({ run: r, output: "line one\n", next_offset: 9, dropped_bytes: 0 });
    results["stop:s1:a1:run-end-0001"] = ok({ ...r, status: "stopped", ended_at: "2026-12-14T10:01:00Z" });
    renderAt();
    const user = userEvent.setup();

    await screen.findByTestId("run-s1-a1-run-end-0001");
    await user.click(within(rowOf(r)).getByRole("button", { name: "View sleep 5" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(await within(panel).findByText(/line one/)).toBeInTheDocument();

    // Stopped, and the history has it as ended: the row stays in Running
    // while its panel is open, and the panel is not started over.
    store = [{ ...r, status: "stopped", exit_code: null, ended_at: "2026-12-14T10:01:00Z" }];
    await user.click(within(rowOf(r)).getByRole("button", { name: "Stop sleep 5" }));
    await waitFor(() => expect(rowOf(r)).toHaveTextContent("Stopped"));
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    await flushPending();
    expect(within(section("Running")).getByTestId("run-s1-a1-run-end-0001")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Earlier" })).not.toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Run output" })).toBe(panel);
    expect(calls.filter((c) => c.path === "/api/v1/app/exec/get-run" && c.body?.offset === 0)).toHaveLength(1);

    // Closed: the run moves to Earlier.
    await user.click(within(panel).getByRole("button", { name: /Close/ }));
    expect(within(section("Earlier")).getByTestId("run-s1-a1-run-end-0001")).toBeInTheDocument();
  });

  it("says no command has run when there is no server", async () => {
    servers.list = [];
    renderAt();
    expect(await screen.findByText("No commands have run yet")).toBeInTheDocument();
  });

  it("names the servers whose agent keeps no history", async () => {
    servers.list = [ALPHA, GAMMA];
    renderAt();
    expect(await screen.findByText("Update the agent of Gamma to see its command history")).toBeInTheDocument();
  });

  it("reads nothing for a chosen server whose agent keeps no history", async () => {
    servers.list = [ALPHA, GAMMA];
    renderAt("/runs?server=s3");
    expect(await screen.findByText("Update the server's agent to see its command history")).toBeInTheDocument();
    await flushPending();
    expect(historyCalls()).toHaveLength(0);
    expect(screen.queryByText("No commands have run yet")).not.toBeInTheDocument();
  });

  it("reads again on a command_run event", async () => {
    renderAt();
    await screen.findByText("No commands have run yet");
    const before = historyCalls().length;
    store = [stored({ run_id: "run-new-0001", server_id: "s2", app_id: "b1", ...live })];
    emit({ type: "command_run", payload: { server_id: "s2", app_id: "" } } as Notification);
    expect(await screen.findByTestId("run-s2-b1-run-new-0001")).toBeInTheDocument();
    expect(historyCalls().length).toBeGreaterThan(before);
  });
});
