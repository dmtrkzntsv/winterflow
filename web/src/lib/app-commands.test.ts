import { describe, expect, it } from "vitest";

import { ApiError } from "@/lib/api";
import {
  AgentFailure,
  canRunCommands,
  DELIVERY_FAILED,
  getRunHistory,
  missingRequired,
  paramErrors,
  runWho,
  secretArgs,
  serviceNames,
  startRefused,
  STOP_NO_ANSWER,
  STOP_UNCONFIRMED,
  stopErrorPrefix,
  type DeclaredCommand,
  type Run,
} from "@/lib/app-commands";
import { fakeAPI } from "@/test/fake-api";

const ACTIVE = 1;
const RESTARTING = 3;

describe("serviceNames", () => {
  it("offers the compose service the agent reports, not a container_name", () => {
    expect(
      serviceNames("a1", [
        { name: "my-postgres", service: "db", status_code: ACTIVE },
        { name: "wf-a1-app-1", service: "app", status_code: ACTIVE },
      ]),
    ).toEqual(["app", "db"]);
  });

  it("offers a service with several replicas once", () => {
    expect(
      serviceNames("a1", [
        { name: "wf-a1-worker-1", service: "worker", status_code: ACTIVE },
        { name: "wf-a1-worker-2", service: "worker", status_code: ACTIVE },
        { name: "wf-a1-worker-3", service: "worker", status_code: ACTIVE },
      ]),
    ).toEqual(["worker"]);
  });

  it("leaves out compose run one-offs and containers that aren't running", () => {
    expect(
      serviceNames("a1", [
        { name: "wf-a1-app-run-1a2b3c", service: "migrate", one_off: true, status_code: ACTIVE },
        { name: "wf-a1-cron-1", service: "cron", status_code: RESTARTING },
        { name: "wf-a1-app-1", service: "app", status_code: ACTIVE },
      ]),
    ).toEqual(["app"]);
  });

  it("reads the service from the name when an older agent reports none", () => {
    expect(
      serviceNames("a1", [
        { name: "wf-a1-app-1", status_code: ACTIVE },
        { name: "wf-a1-app-2", status_code: ACTIVE },
        { name: "other", status_code: ACTIVE },
      ]),
    ).toEqual(["app", "other"]);
  });

  it("adds the services the declared commands name", () => {
    const cmd: DeclaredCommand = { name: "m", service: "db", argv: ["true"], confirm: false, params: null };
    expect(serviceNames("a1", [{ name: "x", service: "app", status_code: ACTIVE }], [cmd])).toEqual(["app", "db"]);
  });
});

const RUN: Run = {
  run_id: "r1",
  app_id: "a1",
  service: "app",
  command: "",
  argv: ["ls"],
  status: "exited",
  exit_code: 0,
  started_at: "2026-12-15T10:00:00Z",
  ended_at: "2026-12-15T10:00:01Z",
  timeout_seconds: 300,
  output_bytes: 0,
  truncated: false,
  output_lost: false,
  started_by: "ui:ana@example.com",
};

describe("runWho", () => {
  it("names the person, and the MCP client they used", () => {
    expect(runWho({ ...RUN, started_by: "ui:ana@example.com", started_by_user: "ana@example.com" })).toBe("ana@example.com");
    expect(runWho({ ...RUN, started_by: "mcp:Claude Code", started_by_user: "ana@example.com" })).toBe("ana@example.com via Claude Code");
    expect(runWho({ ...RUN, started_by: "mcp:session", started_by_user: "ana@example.com" })).toBe("ana@example.com via MCP");
  });

  it("shows an older record as it is", () => {
    expect(runWho({ ...RUN, started_by: "ui:ana@example.com" })).toBe("ui:ana@example.com");
    expect(runWho({ ...RUN, started_by: "mcp:Claude Code" })).toBe("mcp:Claude Code");
    expect(runWho({ ...RUN, started_by: "" })).toBe("");
  });
});

describe("getRunHistory", () => {
  it("asks with the filters given and reads a null list as empty", async () => {
    const api = fakeAPI({ "/api/v1/app/exec/get-history": { runs: null, next_cursor: "" } });
    expect(await getRunHistory({ serverId: "s1", appId: "a1", live: true, limit: 20 })).toEqual({ runs: [], next_cursor: "" });
    expect(new URLSearchParams(api.calls[0].query)).toEqual(new URLSearchParams("server_id=s1&app_id=a1&live=true&limit=20"));
    await getRunHistory({ live: false, cursor: "c2" });
    expect(new URLSearchParams(api.calls[1].query)).toEqual(new URLSearchParams("live=false&cursor=c2"));
  });
});

describe("secret parameters", () => {
  const cmd: DeclaredCommand = {
    name: "reset",
    service: "app",
    argv: ["./cli", "reset", "{user}", "--password={password}"],
    confirm: false,
    params: [
      { name: "user", required: true },
      { name: "password", required: true, secret: true, pattern: "^.{8,}$" },
    ],
  };

  it("checks a secret's value like a plain one, without quoting it", () => {
    expect(missingRequired(cmd, { user: "ana" })).toBe(true);
    expect(missingRequired(cmd, { user: "ana", password: "longenough" })).toBe(false);
    const errs = paramErrors(cmd, { user: "ana", password: "short" });
    expect(errs.password).toBeTruthy();
    expect(errs.password).not.toContain("short");
  });

  it("finds the secret parameters the command line uses", () => {
    expect(secretArgs(cmd)).toEqual(["password"]);
    expect(secretArgs({ ...cmd, argv: ["./cli", "reset", "{user}"] })).toEqual([]);
  });
});

describe("canRunCommands", () => {
  const ctr = (status_code: number, one_off = false) => ({ status_code, one_off });
  const cases: [string, number | undefined, { status_code: number; one_off?: boolean }[] | undefined, boolean][] = [
    ["a running container", 1, [ctr(1)], true],
    ["Idle: a paused and a created container", 2, [ctr(2), ctr(2)], false],
    ["Restarting: its one container restarts", 3, [ctr(3)], false],
    ["Problematic: one failed beside one that runs", 4, [ctr(4), ctr(1)], true],
    ["only a compose run one-off runs", 2, [ctr(5), ctr(1, true)], false],
    ["no container list: the app's status decides (Idle)", 2, [], false],
    ["no container list: the app's status decides (Active)", 1, undefined, true],
    ["no status at all", undefined, undefined, false],
  ];
  for (const [name, status, containers, want] of cases) {
    it(name, () => expect(canRunCommands(status, containers)).toBe(want));
  }
});

describe("startRefused", () => {
  it("refuses a 4xx and the agent's own failure", () => {
    expect(startRefused(new ApiError("bad request", 400))).toBe(true);
    expect(startRefused(new AgentFailure('service "web" has no running container'))).toBe(true);
  });

  it("keeps the run id when the command may have started", () => {
    expect(startRefused(new ApiError("unavailable", 503))).toBe(false);
    expect(startRefused(new AgentFailure(DELIVERY_FAILED))).toBe(false);
    expect(startRefused(new AgentFailure("the run's record could not be read; the command may have started (x)"))).toBe(false);
    expect(startRefused(new AgentFailure("Docker no longer knows this command; it may have started (connection reset)"))).toBe(false);
    expect(startRefused(new TypeError("Failed to fetch"))).toBe(false);
  });
});

describe("stopErrorPrefix", () => {
  it("frames a failure, never a stop of unknown outcome", () => {
    expect(stopErrorPrefix("the process could not be killed")).toBe("Couldn't stop: ");
    expect(stopErrorPrefix(STOP_NO_ANSWER)).toBe("");
    expect(stopErrorPrefix(STOP_UNCONFIRMED)).toBe("");
  });
});
