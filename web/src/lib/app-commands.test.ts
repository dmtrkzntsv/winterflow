import { describe, expect, it } from "vitest";

import { serviceNames, type DeclaredCommand } from "@/lib/app-commands";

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
