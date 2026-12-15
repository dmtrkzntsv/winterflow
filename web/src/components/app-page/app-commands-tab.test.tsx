import type { ReactNode } from "react";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { AppCommandsTab } from "@/components/app-page/app-commands-tab";
import {
  NotificationsContext,
  WaitTimeoutError,
  type Notification,
  type NotificationsContextValue,
} from "@/context/notifications-context-base";
import type { DeclaredCommand, Run, RunList } from "@/lib/app-commands";
import { fakeAPI } from "@/test/fake-api";

const servers = vi.hoisted(() => ({
  list: [] as { id: string; features?: Record<string, boolean> }[],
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
const notifications = { connected: true, subscribe: () => () => {}, waitFor: waitFor_ } as unknown as NotificationsContextValue;
const wrap = (ui: ReactNode) => <NotificationsContext.Provider value={notifications}>{ui}</NotificationsContext.Provider>;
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

let api: ReturnType<typeof fakeAPI>;

function setup(over: { runs?: RunList | null; cached?: object } = {}) {
  api = fakeAPI({
    "/api/v1/server/get-settings": { settings: { exec: over.cached ?? LIMITS }, updated_at: "2026-12-14T09:00:00Z" },
    "/api/v1/app/exec/get-runs": { request_id: "runs" },
    "/api/v1/app/exec/run": { request_id: "run" },
    "/api/v1/app/exec/get-run": { request_id: "get" },
    "/api/v1/app/exec/stop-run": { request_id: "stop" },
  });
  for (const k of Object.keys(results)) delete results[k];
  if (over.runs !== null) results.runs = ok(over.runs ?? list([]));
  // The output panel's reads never answer here (its own tests cover them).
}

function renderTab(props: Partial<Parameters<typeof AppCommandsTab>[0]> = {}) {
  return render(
    wrap(<AppCommandsTab appId="a1" serverId="srv-1" commands={[ADD_USER, MIGRATE, WIPE]} commandsLoading={false} running {...props} />),
  );
}

describe("AppCommandsTab", () => {
  beforeEach(() => {
    servers.list = [{ id: "srv-1", features: { exec: true } }];
    servers.status = { "srv-1": "online" };
    waitFor_.mockClear();
    setup();
  });

  it("lists the declared commands, and the app's runs with the limits", async () => {
    setup({ runs: list([run({ run_id: "run-0002-bbbb", status: "running", exit_code: null, ended_at: null })], 1) });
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
        api = fakeAPI({
          "/api/v1/server/get-settings": { settings: { exec: LIMITS }, updated_at: null },
          "/api/v1/app/exec/get-runs": { request_id: "runs" },
          "/api/v1/app/exec/run": () => (++calls === 1 ? first() : { request_id: "run" }),
        });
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
    setup({ runs: list([run({ run_id: "run-0002-bbbb", status: "running", exit_code: null, ended_at: null })], 1) });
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

  it("opens an ended run's output from its row", async () => {
    const user = userEvent.setup();
    setup({ runs: list([run({ run_id: "run-0003-cccc", command: "migrate" })]) });
    renderTab();
    const row = await screen.findByTestId("run-run-0003-cccc");
    expect(within(row).getByText("Run migrations")).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View Run migrations" }));
    const panel = await screen.findByRole("region", { name: "Run output" });
    expect(within(panel).getByRole("heading", { name: "Run migrations" })).toBeInTheDocument();
    await waitFor(() => expect(api.posted("/api/v1/app/exec/get-run")).toEqual([{ server_id: "srv-1", app_id: "a1", run_id: "run-0003-cccc", offset: 0 }]));
  });

  it("says the agent is too old, offers no Run and asks the agent nothing", () => {
    servers.list = [{ id: "srv-1", features: { ingress: true } }];
    renderTab();
    expect(screen.getByText("Update the server's agent to run commands")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Run/ })).not.toBeInTheDocument();
    expect(api.calls).toHaveLength(0);
  });

  it("asks to start a stopped app, and lists no runs", async () => {
    renderTab({ running: false });
    expect(screen.getByText("Start the app to run commands")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Run/ })).not.toBeInTheDocument();
    expect(await screen.findByText("Timeout 5 min · up to 5 running")).toBeInTheDocument();
    expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-runs")).toBe(false);
  });

  it("says the server is offline and keeps the cached limits", async () => {
    servers.status = {};
    renderTab();
    expect(screen.getByText("Server is offline")).toBeInTheDocument();
    expect(await screen.findByText("Timeout 5 min · up to 5 running")).toBeInTheDocument();
    expect(api.calls.some((c) => c.path === "/api/v1/app/exec/get-runs")).toBe(false);
  });
});
