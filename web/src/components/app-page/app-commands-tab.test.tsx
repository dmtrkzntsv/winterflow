import type { ReactNode } from "react";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { AppCommandsTab } from "@/components/app-page/app-commands-tab";
import { SHOWN_CHARS } from "@/components/app-page/run-output-panel";
import {
  NotificationsContext,
  WaitTimeoutError,
  type Notification,
  type NotificationHandler,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import { DELIVERY_FAILED, type DeclaredCommand, type HistoryRun, type Run, type RunList } from "@/lib/app-commands";
import { fakeAPI } from "@/test/fake-api";

// A secret is "encrypted" to its length only: a body that holds the
// plaintext can only have it from somewhere else.
const encryptSecret = vi.hoisted(() => vi.fn(async (plain: string, key: string) => `ct(${key}):${plain.length}`));
vi.mock("@/lib/ecies", () => ({ encryptSecret }));

const servers = vi.hoisted(() => ({
  list: [] as { id: string; disconnectedAt?: string; features?: Record<string, boolean> }[],
  status: {} as Record<string, string>,
}));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ servers: servers.list, statusByServer: servers.status }),
}));
vi.mock("@/context/use-apps", () => ({
  useApps: () => ({
    containersByApp: {
      a1: [
        { container_id: "c1", name: "wf-a1-app-1", status_code: 1, exit_code: 0 },
        // A container_name: the service comes from the agent's report.
        { container_id: "c2", name: "my-cron", service: "cron", status_code: 1, exit_code: 0 },
        { container_id: "c4", name: "wf-a1-app-run-1a2b", service: "migrate", one_off: true, status_code: 1, exit_code: 0 },
        { container_id: "c3", name: "wf-a1-old-1", status_code: 5, exit_code: 0 },
      ],
    },
  }),
}));

// Each route answers its own request id; waitFor answers by id from
// results (a function: called each time).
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
const wrap = (ui: ReactNode) => (
  <MemoryRouter>
    <NotificationsContext.Provider value={notifications}>{ui}</NotificationsContext.Provider>
  </MemoryRouter>
);
const ok = (payload: unknown) => () => Promise.resolve({ status: 0, payload } as Notification);

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const LIMITS = { timeout_seconds: 300, output_bytes: 1 << 20, per_app: 5, per_server: 50 };

const ADD_USER: DeclaredCommand = {
  name: "add-user",
  label: "Add user",
  description: "Creates a Nextcloud account.",
  service: "app",
  user: "www-data",
  argv: ["php", "occ", "user:add", "--display-name={display}", "{username}"],
  confirm: false,
  params: [
    { name: "username", required: true, pattern: "^[a-z0-9_-]{1,32}$" },
    { name: "display", required: false, description: "Full name" },
  ],
};
const MIGRATE: DeclaredCommand = { name: "migrate", label: "Run migrations", service: "app", argv: ["php", "occ", "upgrade"], confirm: false, params: [] };
const WIPE: DeclaredCommand = { name: "wipe", service: "app", argv: ["php", "occ", "wipe"], confirm: true, params: null };
const RESET: DeclaredCommand = {
  name: "reset-password",
  label: "Reset password",
  service: "app",
  argv: ["./cli", "reset", "{user}", "--password={password}"],
  confirm: false,
  params: [
    { name: "user", required: true },
    { name: "password", required: true, secret: true },
    { name: "note", required: false },
  ],
};
const ROTATE: DeclaredCommand = {
  name: "rotate",
  service: "app",
  argv: ["./cli", "rotate"],
  env: [{ name: "OLD_KEY", value: "{old}" }],
  confirm: false,
  params: [{ name: "old", required: false, secret: true }],
};

const run = (over: Partial<Run>): Run => ({
  run_id: "run-0001-aaaa",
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
  started_by: "ui:ann@example.test",
  ...over,
});
const list = (runs: Run[], running = 0): RunList => ({ runs, limits: LIMITS, running_app: running, running_server: running });
const live = { status: "running" as const, exit_code: null, ended_at: null };

// history is what get-history answers: the live runs and the ended ones.
const history: { live: HistoryRun[]; ended: HistoryRun[] } = { live: [], ended: [] };
const stored = (over: Partial<Run>): HistoryRun => ({ ...run(over), server_id: "srv-1" });

let api: ReturnType<typeof fakeAPI>;

// routes are the API's answers; run is the run route's.
const routes = (over: { cached?: object; run?: unknown } = {}) => ({
  "/api/v1/server/get-settings": { settings: { exec: over.cached ?? LIMITS }, updated_at: "2026-12-14T09:00:00Z" },
  "/api/v1/server/get-public-key": { public_key: "K1" },
  "/api/v1/app/exec/get-history": (_: unknown, q: URLSearchParams) => ({
    runs: q.get("live") === "true" ? history.live : history.ended,
    next_cursor: "",
  }),
  "/api/v1/app/exec/get-runs": { request_id: "runs" },
  "/api/v1/app/exec/run": over.run ?? { request_id: "run" },
  "/api/v1/app/exec/get-run": { request_id: "get" },
  "/api/v1/app/exec/stop-run": { request_id: "stop" },
});

function setup(over: { runs?: RunList | null; cached?: object } = {}) {
  api = fakeAPI(routes(over));
  history.live = [];
  history.ended = [];
  for (const k of Object.keys(results)) delete results[k];
  if (over.runs !== null) results.runs = ok(over.runs ?? list([]));
  // The output panel's reads never answer here (its own tests cover them).
}

function renderTab(props: Partial<Parameters<typeof AppCommandsTab>[0]> = {}) {
  return render(
    wrap(<AppCommandsTab appId="a1" serverId="srv-1" commands={[ADD_USER, MIGRATE, WIPE, RESET, ROTATE]} commandsLoading={false} running {...props} />),
  );
}

describe("AppCommandsTab", () => {
  beforeEach(() => {
    servers.list = [{ id: "srv-1", features: { exec: true, exec_env: true } }];
    servers.status = { "srv-1": "online" };
    handlers = [];
    waitFor_.mockClear();
    encryptSecret.mockClear();
    setup();
  });

  it("lists the declared commands, and the app's stored runs with the limits", async () => {
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    renderTab();
    const declared = screen.getByRole("list", { name: "Declared commands" });
    expect(within(declared).getByText("Creates a Nextcloud account.")).toBeInTheDocument();
    expect(within(declared).getByRole("button", { name: "Run… Add user" })).toBeInTheDocument();
    expect(within(declared).getByRole("button", { name: "Run Run migrations" })).toBeInTheDocument();
    expect(within(declared).getByRole("button", { name: "Run… wipe" })).toBeInTheDocument();
    expect(await screen.findByText("Timeout 5 min · 1 of 5 running")).toBeInTheDocument();
    const row = screen.getByTestId("run-run-0002-bbbb");
    expect(within(row).getByText("php occ status")).toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "Stop php occ status" })).toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "View php occ status" })).toBeInTheDocument();
    expect(api.calls.find((c) => c.path === "/api/v1/app/exec/get-runs")?.query).toBe("?server_id=srv-1&app_id=a1");
    const asked = api.calls.filter((c) => c.path === "/api/v1/app/exec/get-history").map((c) => new URLSearchParams(c.query));
    expect(asked.map((q) => [q.get("server_id"), q.get("app_id"), q.get("live")])).toEqual(
      expect.arrayContaining([
        ["srv-1", "a1", "true"],
        ["srv-1", "a1", "false"],
      ]),
    );
    expect(screen.getByRole("link", { name: "All runs" })).toHaveAttribute("href", "/runs?server=srv-1&app=a1");
  });

  it("shows the live runs, then the newest ended ones, 20 rows in all", async () => {
    history.live = [stored({ run_id: "live-0001", ...live }), stored({ run_id: "live-0002", ...live })];
    history.ended = Array.from({ length: 20 }, (_, i) => stored({ run_id: `ended-${String(i).padStart(4, "0")}` }));
    renderTab();
    const rows = within(await screen.findByRole("list", { name: "Runs" })).getAllByRole("listitem");
    expect(rows).toHaveLength(20);
    expect(rows[0]).toHaveAttribute("data-testid", "run-live-0001");
    expect(rows[1]).toHaveAttribute("data-testid", "run-live-0002");
    expect(rows[19]).toHaveAttribute("data-testid", "run-ended-0017");
  });

  it("reads the history again on a command_run event of the app", async () => {
    renderTab();
    expect(await screen.findByText("No runs yet.")).toBeInTheDocument();
    history.ended = [stored({ run_id: "run-0009-zzzz", argv: ["date"] })];
    act(() => handlers.forEach((h) => h({ type: "command_run", ref: "", payload: { server_id: "srv-1", app_id: "a1" } })));
    expect(await screen.findByTestId("run-run-0009-zzzz")).toBeInTheDocument();
  });

  it("shows the cached limits until the run list answers", async () => {
    setup({ runs: null, cached: { ...LIMITS, timeout_seconds: 600, per_app: 3 } });
    renderTab();
    expect(await screen.findByText("Timeout 10 min · up to 3 running")).toBeInTheDocument();
  });

  it("asks for a declared command's values: Run waits for the required ones, then posts command and params", async () => {
    const user = userEvent.setup();
    results.run = ok(run({ run_id: "x", command: "add-user", status: "running", exit_code: null, ended_at: null }));
    renderTab();
    await user.click(screen.getByRole("button", { name: "Run… Add user" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Full name")).toBeInTheDocument();
    expect(within(dialog).getByText(/Format: \^\[a-z0-9_-\]\{1,32\}\$/)).toBeInTheDocument();
    const runButton = within(dialog).getByRole("button", { name: "Run" });
    expect(runButton).toBeDisabled();
    await user.type(within(dialog).getByLabelText(/username/), "Ann B");
    expect(runButton).toBeEnabled();
    // The pattern is checked on submit.
    await user.click(runButton);
    expect(within(dialog).getByText(/Must match/)).toBeInTheDocument();
    expect(api.posted("/api/v1/app/exec/run")).toHaveLength(0);
    await user.clear(within(dialog).getByLabelText(/username/));
    await user.type(within(dialog).getByLabelText(/username/), "ann");
    await user.type(within(dialog).getByLabelText(/display/), "Ann B");
    await user.click(runButton);
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(1));
    const body = api.posted("/api/v1/app/exec/run")[0] as Record<string, unknown>;
    expect(body).toEqual({
      server_id: "srv-1",
      app_id: "a1",
      run_id: expect.stringMatching(UUID),
      command: "add-user",
      params: { username: "ann", display: "Ann B" },
    });
    // Never a user or workdir with a declared command.
    expect(body).not.toHaveProperty("user");
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(await screen.findByRole("region", { name: "Run output" })).toBeInTheDocument();
  });

  it("asks to confirm a command that wants it", async () => {
    const user = userEvent.setup();
    results.run = ok(run({ run_id: "w", command: "wipe" }));
    renderTab();
    await user.click(screen.getByRole("button", { name: "Run… wipe" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Run wipe?")).toBeInTheDocument();
    expect(within(dialog).getByText("php occ wipe")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Run" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(1));
    expect(api.posted("/api/v1/app/exec/run")[0]).toMatchObject({ command: "wipe" });
    expect(api.posted("/api/v1/app/exec/run")[0]).not.toHaveProperty("params");
  });

  it("runs a command without values or confirm at once", async () => {
    const user = userEvent.setup();
    results.run = ok(run({ run_id: "m", command: "migrate" }));
    renderTab();
    await user.click(screen.getByRole("button", { name: "Run Run migrations" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(1));
    expect(api.posted("/api/v1/app/exec/run")[0]).toEqual({ server_id: "srv-1", app_id: "a1", run_id: expect.stringMatching(UUID), command: "migrate" });
  });

  it("runs a typed command line as argv in the picked service, showing the arguments first", async () => {
    const user = userEvent.setup();
    results.run = ok(run({ run_id: "f" }));
    renderTab();
    const runButton = screen.getByRole("button", { name: "Run" });
    expect(runButton).toBeDisabled();
    await user.type(screen.getByLabelText("Command"), `php occ user:add "Ann B" $HOME`);
    const chips = screen.getByRole("list", { name: "Arguments" });
    expect(within(chips).getAllByRole("listitem").map((li) => li.textContent)).toEqual(["php", "occ", "user:add", "Ann B", "$HOME"]);
    // The running containers' services (never a one-off's) and the declared ones.
    await user.click(screen.getByRole("combobox", { name: "Service" }));
    expect(screen.getAllByRole("option").map((o) => o.textContent)).toEqual(["app", "cron"]);
    await user.click(screen.getByRole("option", { name: "cron" }));
    await user.click(runButton);
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(1));
    expect(api.posted("/api/v1/app/exec/run")[0]).toEqual({
      server_id: "srv-1",
      app_id: "a1",
      run_id: expect.stringMatching(UUID),
      service: "cron",
      argv: ["php", "occ", "user:add", "Ann B", "$HOME"],
    });
  });

  it("won't run a line with an unclosed quote", async () => {
    const user = userEvent.setup();
    renderTab();
    await user.type(screen.getByLabelText("Command"), `echo "hi`);
    expect(screen.getByText("The command has an unclosed quote.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Run" })).toBeDisabled();
  });

  it("shows the agent's refusal as it wrote it", async () => {
    const user = userEvent.setup();
    results.run = () => Promise.resolve({ status: 1, error: "5 runs of this app are live already" } as Notification);
    renderTab();
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    expect(await screen.findByText("5 runs of this app are live already")).toBeInTheDocument();
  });

  it("looks for a start that got no answer in the runs before running it again, with the same run id", async () => {
    const user = userEvent.setup();
    results.run = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    expect(await screen.findByText(/the command may have started/)).toBeInTheDocument();
    const first = (api.posted("/api/v1/app/exec/run")[0] as { run_id: string }).run_id;
    // The list was read again to look for it.
    expect(api.calls.filter((c) => c.path === "/api/v1/app/exec/get-runs").length).toBeGreaterThanOrEqual(2);
    // Running it again reuses the id: the agent never starts it twice.
    results.run = ok(run({ run_id: first, argv: ["ls"] }));
    await user.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(2));
    expect((api.posted("/api/v1/app/exec/run")[1] as { run_id: string }).run_id).toBe(first);
    // After a definite answer, the next run is a new one.
    await user.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(3));
    expect((api.posted("/api/v1/app/exec/run")[2] as { run_id: string }).run_id).not.toBe(first);
  });

  // The first start fails as given; a second click must reuse its run id
  // when the start may have reached the agent, and make a new one when it
  // surely started nothing.
  const failedStarts: { name: string; fail: () => void; text: RegExp; keeps: boolean }[] = [
    {
      // A dispatch that failed perhaps after the publish (the API's 503).
      name: "the API could not hand the start on",
      fail: () => setRun(() => Object.assign(new Error("failed to run command"), { status: 503 })),
      text: /failed to run command: the command may have started/,
      keeps: true,
    },
    {
      name: "the hub could not deliver it",
      fail: () => (results.run = () => Promise.resolve({ status: 1, error: "failed to deliver command to agent" } as Notification)),
      text: /failed to deliver command to agent: the command may have started/,
      keeps: true,
    },
    {
      name: "the agent knows the run id but could not read its record",
      fail: () =>
        (results.run = () =>
          Promise.resolve({ status: 1, error: "the run's record could not be read; the command may have started (run record x: bad JSON)" } as Notification)),
      text: /the run's record could not be read/,
      keeps: true,
    },
    {
      name: "the API refused it before sending (an agent too old)",
      fail: () => setRun(() => new Error("update the server's agent to use this")),
      text: /^update the server's agent to use this$/,
      keeps: false,
    },
    {
      name: "the API refused the caller",
      fail: () => setRun(() => Object.assign(new Error("forbidden"), { status: 403 })),
      text: /^forbidden$/,
      keeps: false,
    },
    {
      name: "the agent refused it",
      fail: () => (results.run = () => Promise.resolve({ status: 1, error: "5 runs of this app are live already" } as Notification)),
      text: /^5 runs of this app are live already$/,
      keeps: false,
    },
  ];
  // setRun makes the run route's first answer fail (later ones accept).
  let setRun: (first: () => unknown) => void;
  for (const c of failedStarts) {
    it(`${c.keeps ? "keeps" : "drops"} the run id when ${c.name}`, async () => {
      const user = userEvent.setup();
      let calls = 0;
      setRun = (first) => {
        api = fakeAPI(routes({ run: () => (++calls === 1 ? first() : { request_id: "run" }) }));
      };
      c.fail();
      renderTab();
      await user.type(screen.getByLabelText("Command"), "ls");
      await user.click(screen.getByRole("button", { name: "Run" }));
      expect(await screen.findByText(c.text)).toBeInTheDocument();
      const first = (api.posted("/api/v1/app/exec/run")[0] as { run_id: string }).run_id;
      // A start that may have started is looked for in the run list.
      const reads = api.calls.filter((c) => c.path === "/api/v1/app/exec/get-runs").length;
      expect(reads).toBeGreaterThanOrEqual(c.keeps ? 2 : 1);
      results.run = ok(run({ run_id: "next", argv: ["ls"] }));
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(2));
      const second = (api.posted("/api/v1/app/exec/run")[1] as { run_id: string }).run_id;
      if (c.keeps) expect(second).toBe(first);
      else expect(second).not.toBe(first);
    });
  }

  it("runs one start at a time, and keeps each place's unknown start for its retry", async () => {
    const user = userEvent.setup();
    results.run = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    expect(await screen.findByText(/the command may have started/)).toBeInTheDocument();
    // Another command runs in between, and is still running.
    results.run = () => new Promise<Notification>(() => {});
    await user.click(screen.getByRole("button", { name: "Run Run migrations" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(2));
    expect(screen.getByRole("button", { name: "Run" })).toBeDisabled();
  });

  it("retries an unknown start with its own run id after another command ran", async () => {
    const user = userEvent.setup();
    results.run = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    expect(await screen.findByText(/the command may have started/)).toBeInTheDocument();
    const first = (api.posted("/api/v1/app/exec/run")[0] as { run_id: string }).run_id;
    results.run = ok(run({ run_id: "m", command: "migrate" }));
    await user.click(screen.getByRole("button", { name: "Run Run migrations" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(2));
    await waitFor(() => expect(screen.getByRole("button", { name: "Run" })).toBeEnabled());
    await user.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(3));
    expect((api.posted("/api/v1/app/exec/run")[2] as { run_id: string }).run_id).toBe(first);
  });

  it("looks for an unknown start in the newest list when a newer read overtook its own", async () => {
    const user = userEvent.setup();
    // The mount's list read never answers; the start then times out.
    results.runs = () => new Promise<Notification>(() => {});
    let fail!: (e: Error) => void;
    results.run = () => new Promise<Notification>((_, reject) => (fail = reject));
    renderTab();
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/run")).toHaveLength(1));
    const id = (api.posted("/api/v1/app/exec/run")[0] as { run_id: string }).run_id;
    // The lookup's own read is overtaken by a Refresh whose list has it.
    let lookup!: (n: Notification) => void;
    results.runs = () => new Promise<Notification>((r) => (lookup = r));
    fail(new WaitTimeoutError());
    await waitFor(() => expect(api.calls.filter((c) => c.path === "/api/v1/app/exec/get-runs")).toHaveLength(2));
    const own = lookup;
    results.runs = ok(list([run({ run_id: id, argv: ["ls"], status: "running", exit_code: null, ended_at: null })], 1));
    await user.click(screen.getByRole("button", { name: "Refresh runs" }));
    own({ status: 0, payload: list([]) } as Notification);
    expect(await screen.findByRole("region", { name: "Run output" })).toBeInTheDocument();
    expect(screen.queryByText(/the command may have started/)).not.toBeInTheDocument();
  });

  it("opens a start that got no answer once the run list has it", async () => {
    const user = userEvent.setup();
    results.run = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    await waitFor(() => expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-runs")).toBe(true));
    // The next list read holds whatever id was posted.
    results.runs = () => {
      const posted = api.posted("/api/v1/app/exec/run")[0] as { run_id: string } | undefined;
      return ok(list(posted ? [run({ run_id: posted.run_id, argv: ["ls"], status: "running", exit_code: null, ended_at: null })] : [], 1))();
    };
    await user.type(screen.getByLabelText("Command"), "ls");
    await user.click(screen.getByRole("button", { name: "Run" }));
    expect(await screen.findByRole("region", { name: "Run output" })).toBeInTheDocument();
    expect(screen.queryByText(/the command may have started/)).not.toBeInTheDocument();
  });

  it("stops a run from its row: Stopping while the agent works, the error as the agent wrote it", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    let answer!: (n: Notification) => void;
    results.stop = () => new Promise((r) => (answer = r));
    renderTab();
    const row = await screen.findByTestId("run-run-0002-bbbb");
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    expect(within(row).getByRole("button", { name: "Stopping php occ status" })).toBeDisabled();
    expect(api.posted("/api/v1/app/exec/stop-run")).toEqual([{ server_id: "srv-1", app_id: "a1", run_id: "run-0002-bbbb" }]);
    // A stop can take minutes on the agent.
    expect(waitFor_).toHaveBeenCalledWith("stop", 250_000);
    answer({ status: 1, error: "the process could not be killed: helper exited 1" } as Notification);
    expect(await within(row).findByText(/helper exited 1/)).toBeInTheDocument();
    expect(within(row).getByRole("button", { name: "Stop php occ status" })).toBeEnabled();
  });

  it("says what became of a stop that got no answer: still under way, or not confirmed", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    results.stop = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    const row = await screen.findByTestId("run-run-0002-bbbb");
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    expect(await within(row).findByText(/^No answer from the server: the stop may still be under way\.$/)).toBeInTheDocument();
    expect(row).not.toHaveTextContent("Couldn't stop");

    // The run list can't be read either: the stop could not be confirmed.
    results.runs = () => Promise.reject(new WaitTimeoutError());
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    expect(await within(row).findByText(/^The stop could not be confirmed: check the run again\.$/)).toBeInTheDocument();
    expect(row).not.toHaveTextContent("Couldn't stop");
  });

  it("shows a run as ended when its stop got no answer but the agent's list says it ended", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    results.stop = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    const row = await screen.findByTestId("run-run-0002-bbbb");
    results.runs = ok(list([run({ run_id: "run-0002-bbbb", status: "stopped", exit_code: null })]));
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    await waitFor(() => expect(screen.getByTestId("run-run-0002-bbbb")).toHaveTextContent("Stopped"));
    expect(screen.queryByRole("button", { name: "Stop php occ status" })).not.toBeInTheDocument();
  });

  it("looks up a stop the hub could not deliver: it may have arrived", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    results.stop = () => Promise.resolve({ status: 1, error: DELIVERY_FAILED } as Notification);
    renderTab();
    const row = await screen.findByTestId("run-run-0002-bbbb");
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    expect(await within(row).findByText(/the stop may still be under way/)).toBeInTheDocument();
    expect(row).not.toHaveTextContent("Couldn't stop");
  });

  it("drops a stop's note once the run reads ended", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0002-bbbb", ...live })], 1) });
    history.live = [stored({ run_id: "run-0002-bbbb", ...live })];
    results.stop = () => Promise.reject(new WaitTimeoutError());
    renderTab();
    const row = await screen.findByTestId("run-run-0002-bbbb");
    await user.click(within(row).getByRole("button", { name: "Stop php occ status" }));
    expect(await within(row).findByText(/the stop may still be under way/)).toBeInTheDocument();

    // The stop went through after all: the history has the run as ended.
    history.live = [];
    history.ended = [stored({ run_id: "run-0002-bbbb", status: "stopped", exit_code: null })];
    act(() => handlers.forEach((h) => h({ type: "command_run", ref: "", payload: { server_id: "srv-1", app_id: "a1" } })));
    await waitFor(() => expect(screen.getByTestId("run-run-0002-bbbb")).toHaveTextContent("Stopped"));
    expect(screen.getByTestId("run-run-0002-bbbb")).not.toHaveTextContent("the stop may still be under way");
  });

  it("opens an ended run by its ended record when the agent's list still has it live with as much output", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0007-gggg", argv: ["sleep", "9"], output_bytes: 10, ...live })], 1) });
    history.ended = [stored({ run_id: "run-0007-gggg", argv: ["sleep", "9"], output_bytes: 10 })];
    renderTab();
    expect(await screen.findByText("Timeout 5 min · 1 of 5 running")).toBeInTheDocument();
    const row = await screen.findByTestId("run-run-0007-gggg");
    await user.click(within(row).getByRole("button", { name: "View sleep 9" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(within(panel).getByText(/^Exit 0/)).toBeInTheDocument();
    expect(within(panel).queryByRole("button", { name: "Stop" })).not.toBeInTheDocument();
  });

  it("opens an ended run's output from its row", async () => {
    const user = userEvent.setup();
    setup();
    history.ended = [stored({ run_id: "run-0003-cccc", command: "migrate" })];
    renderTab();
    const row = await screen.findByTestId("run-run-0003-cccc");
    expect(within(row).getByText("Run migrations")).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View Run migrations" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(within(panel).getByRole("heading", { name: "Run migrations" })).toBeInTheDocument();
    await waitFor(() => expect(api.posted("/api/v1/app/exec/get-run")).toEqual([{ server_id: "srv-1", app_id: "a1", run_id: "run-0003-cccc", offset: 0 }]));
  });

  it("opens a long live run from its row near its end, by the agent's newer record", async () => {
    const user = userEvent.setup();
    const size = 4 << 20;
    // The stored record says 0 bytes; the agent's list knows better.
    setup({ runs: list([run({ run_id: "run-0006-ffff", argv: ["tail", "-f"], output_bytes: size, ...live })], 1) });
    history.live = [stored({ run_id: "run-0006-ffff", argv: ["tail", "-f"], output_bytes: 0, ...live })];
    renderTab();
    expect(await screen.findByText("Timeout 5 min · 1 of 5 running")).toBeInTheDocument();
    const row = await screen.findByTestId("run-run-0006-ffff");
    await user.click(within(row).getByRole("button", { name: "View tail -f" }));
    await waitFor(() => expect(api.posted("/api/v1/app/exec/get-run")).toHaveLength(1));
    expect((api.posted("/api/v1/app/exec/get-run")[0] as { offset: number }).offset).toBe(size - SHOWN_CHARS);
  });

  it("says the agent is too old, offers no Run and asks the agent nothing", () => {
    servers.list = [{ id: "srv-1", features: { ingress: true } }];
    renderTab();
    expect(screen.getByText("Update the server's agent to run commands")).toBeInTheDocument();
    expect(screen.getByText("Update the server's agent to see its command history")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Run/ })).not.toBeInTheDocument();
    expect(api.calls).toHaveLength(0);
  });

  it("old agent: runs commands but has no history and no variables", async () => {
    servers.list = [{ id: "srv-1", features: { exec: true } }];
    renderTab();
    expect(await screen.findByText("Update the server's agent to see its command history")).toBeInTheDocument();
    expect(screen.getByLabelText("Command")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Add variable" })).not.toBeInTheDocument();
    expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-history")).toBe(false);
  });

  it("history readable while the app is stopped: the form gives way to the hint", async () => {
    const user = userEvent.setup();
    history.ended = [stored({ run_id: "run-0004-dddd", argv: ["date"] })];
    renderTab({ running: false });
    expect(screen.getByText("Start the app to run commands")).toBeInTheDocument();
    expect(screen.queryByLabelText("Command")).not.toBeInTheDocument();
    expect(await screen.findByText("Timeout 5 min · up to 5 running")).toBeInTheDocument();
    const row = await screen.findByTestId("run-run-0004-dddd");
    // The agent isn't asked for its list while the app is stopped.
    expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-runs")).toBe(false);
    await user.click(within(row).getByRole("button", { name: "View date" }));
    expect(await screen.findByRole("region", { name: "Run output" })).toBeInTheDocument();
  });

  it("keeps the history on an offline server, without Stop, and reads no output", async () => {
    const user = userEvent.setup();
    servers.status = {};
    history.live = [stored({ run_id: "run-0005-eeee", argv: ["sleep", "100"], ...live })];
    renderTab();
    expect(screen.getByText("Server is offline")).toBeInTheDocument();
    expect(await screen.findByText("Timeout 5 min · up to 5 running")).toBeInTheDocument();
    const row = await screen.findByTestId("run-run-0005-eeee");
    expect(within(row).getByText(/^Running when the server went offline/)).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View sleep 100" }));
    expect(await screen.findByText("The server is offline, so the output can't be read")).toBeInTheDocument();
    expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-runs" || c.path === "/api/v1/app/exec/get-run")).toBe(false);
  });

  it("keeps the history of a disconnected server, without Stop or a word on updating its agent", async () => {
    const user = userEvent.setup();
    servers.status = {};
    servers.list = [{ id: "srv-1", disconnectedAt: "2027-01-01T10:00:00Z", features: { exec: true, exec_env: true } }];
    history.live = [stored({ run_id: "run-0005-eeee", argv: ["sleep", "100"], ...live })];
    renderTab({ running: false });
    const row = await screen.findByTestId("run-run-0005-eeee");
    expect(row).toHaveTextContent("Running when the server was disconnected");
    expect(within(row).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
    expect(screen.queryByText(/offline|Start the app|Update the server/)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Run/ })).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View sleep 100" }));
    expect(await screen.findByText("The server is disconnected, so the output can't be read")).toBeInTheDocument();
  });

  it("says that a disconnected server whose agent kept no history has none", () => {
    servers.status = {};
    servers.list = [{ id: "srv-1", disconnectedAt: "2027-01-01T10:00:00Z", features: {} }];
    renderTab({ running: false });
    expect(screen.getByText("No command history")).toBeInTheDocument();
    expect(screen.queryByText(/Update the server/)).not.toBeInTheDocument();
  });

  describe("variables and secrets", () => {
    // typeRow adds a variable row and fills it.
    async function addRow(user: ReturnType<typeof userEvent.setup>, name: string, value: string, secret = false) {
      await user.click(screen.getByRole("button", { name: "Add variable" }));
      const names = screen.getAllByLabelText("Variable name");
      await user.type(names[names.length - 1], name);
      if (secret) {
        const switches = screen.getAllByRole("switch", { name: "Secret" });
        await user.click(switches[switches.length - 1]);
      }
      const values = screen.getAllByLabelText("Variable value");
      await user.type(values[values.length - 1], value);
    }
    const posted = () => api.posted("/api/v1/app/exec/run") as { run_id: string; env?: unknown; secrets?: unknown; params?: unknown }[];

    it("encrypted value sent and the plaintext absent from the request body", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v", argv: ["psql"] }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "psql -U {{DB_USER}");
      await addRow(user, "DB_USER", "ana");
      await addRow(user, "PGPASSWORD", "hunter2", true);
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0]).toEqual({
        server_id: "srv-1",
        app_id: "a1",
        run_id: expect.stringMatching(UUID),
        service: "app",
        argv: ["psql", "-U", "{DB_USER}"],
        env: [
          { name: "DB_USER", value: "ana", secret: false },
          { name: "PGPASSWORD", value: "ct(K1):7", secret: true },
        ],
      });
      expect(encryptSecret).toHaveBeenCalledWith("hunter2", "K1");
      // Nothing sent anywhere holds the secret.
      expect(JSON.stringify(api.calls)).not.toContain("hunter2");
      expect(api.calls.some((c) => c.path === "/api/v1/server/get-public-key")).toBe(true);
    });

    it("reads no key for a start without secrets", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v" }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "A", "1");
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(api.calls.some((c) => c.path === "/api/v1/server/get-public-key")).toBe(false);
    });

    it("says a server without a key can't take secrets, and sends nothing", async () => {
      const user = userEvent.setup();
      api = fakeAPI({ ...routes(), "/api/v1/server/get-public-key": new Error("public key unavailable for this server") });
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "PASS", "hunter2", true);
      await user.click(screen.getByRole("button", { name: "Run" }));
      expect(await screen.findByText("This server has no encryption key yet, so secrets can't be sent")).toBeInTheDocument();
      expect(posted()).toHaveLength(0);
    });

    it("secret cleared after a start: a plain value stays", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v" }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "USER", "ana");
      await addRow(user, "PASS", "hunter2", true);
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      await waitFor(() => expect(screen.getAllByLabelText("Variable value")[1]).toHaveValue(""));
      expect(screen.getAllByLabelText("Variable value")[0]).toHaveValue("ana");
      // The next run asks for it: not an error.
      expect(screen.getByText("Run asks for the secret's value.")).not.toHaveClass("text-destructive");
      await user.click(screen.getByRole("button", { name: "Run" }));
      const dialog = await screen.findByRole("dialog", { name: "Enter values to run" });
      await user.type(within(dialog).getByLabelText("PASS"), "hunter3{Enter}");
      await waitFor(() => expect(posted()).toHaveLength(2));
      expect(posted()[1].env).toEqual([
        { name: "USER", value: "ana", secret: false },
        { name: "PASS", value: expect.any(String), secret: true },
      ]);
      expect(JSON.stringify(posted())).not.toContain("hunter3");
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    });

    it("keeps a secret for the retry of a start with unknown outcome", async () => {
      const user = userEvent.setup();
      results.run = () => Promise.reject(new WaitTimeoutError());
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "PASS", "hunter2", true);
      await user.click(screen.getByRole("button", { name: "Run" }));
      expect(await screen.findByText(/the command may have started/)).toBeInTheDocument();
      expect(screen.getByLabelText("Variable value")).toHaveValue("hunter2");
    });

    it("asks for the values of a {NAME} no row defines, as secrets unless unticked", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v" }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "psql --password={{PASS} -h {{HOST}{Enter}");
      const dialog = await screen.findByRole("dialog", { name: "Enter values to run" });
      expect(posted()).toHaveLength(0);
      const pass = within(dialog).getByLabelText("PASS");
      expect(pass).toHaveAttribute("type", "password");
      // A secret needs a value; a plain one may be empty.
      expect(within(dialog).getByRole("button", { name: "Run" })).toBeDisabled();
      await user.type(pass, "hunter2");
      await user.click(within(dialog).getByRole("checkbox", { name: "HOST is a secret" }));
      await user.type(within(dialog).getByLabelText("HOST"), "db");
      expect(within(dialog).getByText(/^A secret used as \{NAME\} shows in the server's process list/)).toBeInTheDocument();
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0]).toMatchObject({
        argv: ["psql", "--password={PASS}", "-h", "{HOST}"],
        env: [
          { name: "PASS", value: expect.any(String), secret: true },
          { name: "HOST", value: "db", secret: false },
        ],
      });
      expect(JSON.stringify(posted())).not.toContain("hunter2");
      // The values stay as rows, the secret's emptied.
      await waitFor(() => expect(screen.getAllByLabelText("Variable value").map((i) => (i as HTMLInputElement).value)).toEqual(["", "db"]));

      // Another command without them is not asked for them, nor sent them.
      await user.clear(screen.getByLabelText("Command"));
      await user.type(screen.getByLabelText("Command"), "ls{Enter}");
      await waitFor(() => expect(posted()).toHaveLength(2));
      expect(posted()[1]).not.toHaveProperty("env");
      expect(screen.queryByLabelText("Variable name")).not.toBeInTheDocument();
    });

    it("runs a {NAME} as typed when told to, and sends nothing when the popup is closed", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v" }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "echo {{HOST}{Enter}");
      await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
      expect(posted()).toHaveLength(0);

      await user.click(screen.getByRole("button", { name: "Run" }));
      await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Run as typed" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0]).toMatchObject({ argv: ["echo", "{HOST}"] });
      expect(posted()[0]).not.toHaveProperty("env");
    });

    it("keeps the run id and the popup's values for the retry of an unknown start", async () => {
      const user = userEvent.setup();
      results.run = () => Promise.reject(new WaitTimeoutError());
      renderTab();
      await user.type(screen.getByLabelText("Command"), "echo {{PASS}{Enter}");
      const dialog = await screen.findByRole("dialog");
      await user.type(within(dialog).getByLabelText("PASS"), "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      expect(await screen.findByText(/the command may have started/)).toBeInTheDocument();
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(2));
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
      expect(posted()[1].run_id).toBe(posted()[0].run_id);
    });

    it("does not ask for a reserved name: it can only run as typed", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "v" }));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "echo {{WF_X}");
      expect(screen.getByText("{WF_X} is a reserved name: it is passed as typed.")).toBeInTheDocument();
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
    });

    it("both warnings: a secret in the command line, and a {NAME} no row defines", async () => {
      const user = userEvent.setup();
      renderTab();
      await user.type(screen.getByLabelText("Command"), "psql --password={{PASS} -h {{HOST}");
      await addRow(user, "PASS", "hunter2", true);
      expect(screen.getByText(/\{PASS\} puts a secret in the command line: it shows in the server's process list/)).toBeInTheDocument();
      expect(screen.getByText("Run asks for the value of {HOST}.")).toBeInTheDocument();
      // A warning doesn't block.
      expect(screen.getByRole("button", { name: "Run" })).toBeEnabled();
      expect(document.body.textContent).not.toContain("hunter2");
    });

    it("reuses the run id only for unchanged input", async () => {
      const user = userEvent.setup();
      results.run = () => Promise.reject(new WaitTimeoutError());
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "PASS", "hunter2", true);
      const runButton = screen.getByRole("button", { name: "Run" });
      const ids = () => posted().map((b) => b.run_id);
      const start = async (n: number) => {
        await user.click(runButton);
        await waitFor(() => expect(posted()).toHaveLength(n));
        await screen.findByText(/the command may have started/);
        await waitFor(() => expect(runButton).toBeEnabled());
      };
      await start(1);
      // Unchanged: the same run id.
      await start(2);
      expect(ids()[1]).toBe(ids()[0]);
      // Edited, even back to the same value: a new one.
      const value = screen.getByLabelText("Variable value");
      await user.type(value, "x{Backspace}");
      expect(value).toHaveValue("hunter2");
      await start(3);
      expect(ids()[2]).not.toBe(ids()[1]);
      await start(4);
      expect(ids()[3]).toBe(ids()[2]);
      // Removed and added again with the same name and value: a new one.
      await user.click(screen.getByRole("button", { name: "Remove PASS" }));
      await addRow(user, "PASS", "hunter2", true);
      await start(5);
      expect(ids()[4]).not.toBe(ids()[3]);
      // No key ever held the value.
      expect(new Set(ids()).size).toBe(3);

      // A declared command: the dialog reopened is new input too.
      await user.click(screen.getByRole("button", { name: "Run… Reset password" }));
      let dialog = await screen.findByRole("dialog");
      await user.type(within(dialog).getByLabelText(/^user/), "ana");
      await user.type(within(dialog).getByLabelText(/^password/), "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(6));
      await within(dialog).findByText(/the command may have started/);
      await waitFor(() => expect(within(dialog).getByRole("button", { name: "Run" })).toBeEnabled());
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(7));
      expect(ids()[6]).toBe(ids()[5]);
      await waitFor(() => expect(within(dialog).getByRole("button", { name: "Run" })).toBeEnabled());
      await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
      await user.click(screen.getByRole("button", { name: "Run… Reset password" }));
      dialog = await screen.findByRole("dialog");
      await user.type(within(dialog).getByLabelText(/^user/), "ana");
      await user.type(within(dialog).getByLabelText(/^password/), "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(8));
      expect(ids()[7]).not.toBe(ids()[6]);
      expect(JSON.stringify(api.calls)).not.toContain("hunter2");
    });

    it("locks the variable rows and the parameter fields while a start is in flight", async () => {
      const user = userEvent.setup();
      let answer!: (n: Notification) => void;
      results.run = () => new Promise<Notification>((r) => (answer = r));
      renderTab();
      await user.type(screen.getByLabelText("Command"), "env");
      await addRow(user, "PASS", "hunter2", true);
      await user.click(screen.getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(screen.getByLabelText("Variable name")).toBeDisabled();
      expect(screen.getByLabelText("Variable value")).toBeDisabled();
      expect(screen.getByRole("switch", { name: "Secret" })).toBeDisabled();
      expect(screen.getByRole("button", { name: "Add variable" })).toBeDisabled();
      answer({ status: 0, payload: run({ run_id: "v" }) } as Notification);
      await waitFor(() => expect(screen.getByLabelText("Variable value")).toBeEnabled());

      results.run = () => new Promise<Notification>(() => {});
      await user.click(screen.getByRole("button", { name: "Run… Reset password" }));
      const dialog = await screen.findByRole("dialog");
      await user.type(within(dialog).getByLabelText(/^user/), "ana");
      await user.type(within(dialog).getByLabelText(/^password/), "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(2));
      expect(within(dialog).getByLabelText(/^user/)).toBeDisabled();
      expect(within(dialog).getByLabelText(/^password/)).toBeDisabled();
      expect(within(dialog).getByLabelText(/^note/)).toBeDisabled();
    });

    it("sends a declared command's secret parameter in secrets, never in params", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "d", command: "reset-password" }));
      renderTab();
      await user.click(screen.getByRole("button", { name: "Run… Reset password" }));
      const dialog = await screen.findByRole("dialog");
      const secret = within(dialog).getByLabelText(/^password/);
      expect(secret).toHaveAttribute("type", "password");
      expect(secret).toHaveAttribute("autocomplete", "new-password");
      // The command line uses it: the process list shows it.
      expect(within(dialog).getByText(/\{password\} puts a secret in the command line/)).toBeInTheDocument();
      await user.type(within(dialog).getByLabelText(/^user/), "ana");
      await user.type(secret, "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0]).toEqual({
        server_id: "srv-1",
        app_id: "a1",
        run_id: expect.stringMatching(UUID),
        command: "reset-password",
        params: { user: "ana", note: "" },
        secrets: { password: "ct(K1):7" },
      });
      expect(JSON.stringify(api.calls)).not.toContain("hunter2");
    });

    it("leaves an empty optional secret out of both params and secrets", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "d", command: "rotate" }));
      renderTab();
      await user.click(screen.getByRole("button", { name: "Run… rotate" }));
      const dialog = await screen.findByRole("dialog");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0]).toEqual({ server_id: "srv-1", app_id: "a1", run_id: expect.stringMatching(UUID), command: "rotate" });
      expect(api.calls.some((c) => c.path === "/api/v1/server/get-public-key")).toBe(false);
    });

    it("confirm masks a secret", async () => {
      const user = userEvent.setup();
      results.run = ok(run({ run_id: "d", command: "reset-password" }));
      renderTab({ commands: [{ ...RESET, confirm: true }] });
      await user.click(screen.getByRole("button", { name: "Run… Reset password" }));
      const dialog = await screen.findByRole("dialog");
      await user.type(within(dialog).getByLabelText(/^user/), "ana");
      await user.type(within(dialog).getByLabelText(/^password/), "hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      expect(within(dialog).getByText("Run Reset password?")).toBeInTheDocument();
      expect(within(dialog).getByText("••••••")).toBeInTheDocument();
      expect(dialog.textContent).not.toContain("hunter2");
      await user.click(within(dialog).getByRole("button", { name: "Run" }));
      await waitFor(() => expect(posted()).toHaveLength(1));
      expect(posted()[0].secrets).toEqual({ password: "ct(K1):7" });
    });
  });
});
