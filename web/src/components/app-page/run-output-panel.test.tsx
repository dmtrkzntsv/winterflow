import type { ReactNode } from "react";
import { act, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { POLL_MS, RunOutputPanel, SHOWN_CHARS } from "@/components/app-page/run-output-panel";
import { NotificationsContext, type Notification, type NotificationsContextValue } from "@/context/notifications-context-base";
import type { Run, RunRead } from "@/lib/app-commands";
import { fakeAPI } from "@/test/fake-api";

const waitFor_ = vi.fn<(ref: string) => Promise<Notification>>();
const notifications = { connected: true, subscribe: () => () => {}, waitFor: waitFor_ } as unknown as NotificationsContextValue;
const wrap = (ui: ReactNode) => <NotificationsContext.Provider value={notifications}>{ui}</NotificationsContext.Provider>;

const RUN: Run = {
  run_id: "11111111-2222-4333-8444-555555555555",
  app_id: "a1",
  service: "app",
  command: "",
  argv: ["php", "occ", "files:scan"],
  status: "running",
  exit_code: null,
  started_at: "2026-12-14T10:00:00Z",
  ended_at: null,
  timeout_seconds: 300,
  output_bytes: 0,
  truncated: false,
  output_lost: false,
  started_by: "ui:ann@example.test",
};

// read is one get-run answer.
const read = (over: Omit<Partial<RunRead>, "run"> & { run?: Partial<Run> }): Notification =>
  ({
    status: 0,
    payload: { output: "", next_offset: 0, dropped_bytes: 0, ...over, run: { ...RUN, ...over.run } },
  }) as Notification;

let hidden = false;
let api: ReturnType<typeof fakeAPI>;
const offsets = () => api.posted("/api/v1/app/exec/get-run").map((b) => (b as { offset: number }).offset);

function renderPanel(over: Partial<Parameters<typeof RunOutputPanel>[0]> = {}) {
  const onRun = vi.fn();
  const utils = render(
    wrap(
      <RunOutputPanel
        serverId="srv-1"
        appId="a1"
        initial={RUN}
        stopping={false}
        stopError=""
        canStop
        onStop={() => {}}
        onClose={() => {}}
        onRun={onRun}
        {...over}
      />,
    ),
  );
  return { ...utils, onRun };
}

// flush lets the pending reads and timers due within ms run.
const flush = (ms = 0) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

describe("RunOutputPanel", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    hidden = false;
    Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
    api = fakeAPI({ "/api/v1/app/exec/get-run": { request_id: "g" } });
    waitFor_.mockReset();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("reads again every 2 s while the run is live, from the answer's next_offset", async () => {
    waitFor_
      .mockResolvedValueOnce(read({ output: "héllo\n", next_offset: 7, run: { output_bytes: 7 } }))
      .mockResolvedValueOnce(read({ output: "world\n", next_offset: 13, run: { output_bytes: 13 } }))
      .mockResolvedValue(read({ output: "", next_offset: 13, run: { output_bytes: 13 } }));
    const { onRun } = renderPanel();
    await flush();
    expect(offsets()).toEqual([0]);
    expect(screen.getByTestId("run-output")).toHaveTextContent("héllo");
    await flush(POLL_MS - 1);
    expect(offsets()).toEqual([0]);
    await flush(1);
    // Bytes, not characters: "héllo\n" is 7 bytes.
    expect(offsets()).toEqual([0, 7]);
    expect(screen.getByTestId("run-output").textContent).toBe("héllo\nworld\n");
    expect(waitFor_).toHaveBeenCalledWith("g", 20_000);
    expect(onRun).toHaveBeenCalledTimes(2);
  });

  it("stops once the run ended and its output is read", async () => {
    waitFor_.mockResolvedValue(read({ output: "done\n", next_offset: 5, run: { status: "exited", exit_code: 0, output_bytes: 5, ended_at: "2026-12-14T10:00:12Z" } }));
    renderPanel();
    await flush();
    await flush(POLL_MS * 5);
    expect(offsets()).toEqual([0]);
    expect(screen.getByText("Exit 0 · 12 s")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Stop" })).not.toBeInTheDocument();
  });

  it("keeps reading an ended run at once while output is left", async () => {
    waitFor_
      .mockResolvedValueOnce(read({ output: "a", next_offset: 4, run: { status: "exited", exit_code: 1, output_bytes: 8 } }))
      .mockResolvedValueOnce(read({ output: "b", next_offset: 8, run: { status: "exited", exit_code: 1, output_bytes: 8 } }));
    renderPanel();
    await flush();
    await flush();
    expect(offsets()).toEqual([0, 4]);
    await flush(POLL_MS * 3);
    expect(offsets()).toEqual([0, 4]);
    expect(screen.getByTestId("run-output").textContent).toBe("ab");
  });

  it("gives up on an ended run whose reads no longer move", async () => {
    waitFor_.mockResolvedValue(read({ output: "", next_offset: 4, run: { status: "lost", output_bytes: 8 } }));
    renderPanel();
    await flush();
    await flush(POLL_MS * 3);
    expect(offsets()).toEqual([0, 4]);
    expect(screen.getByText("The rest of the output couldn't be read.")).toBeInTheDocument();
  });

  it("reads nothing while the page is hidden, and again once it is shown", async () => {
    hidden = true;
    waitFor_.mockResolvedValue(read({ output: "x", next_offset: 1, run: { output_bytes: 1 } }));
    renderPanel();
    await flush(POLL_MS * 3);
    expect(offsets()).toEqual([]);
    hidden = false;
    document.dispatchEvent(new Event("visibilitychange"));
    await flush();
    expect(offsets()).toEqual([0]);
    hidden = true;
    await flush(POLL_MS * 3);
    expect(offsets()).toEqual([0]);
  });

  it("drops a read that answers after the panel closed", async () => {
    let answer!: (n: Notification) => void;
    waitFor_.mockReturnValueOnce(new Promise((r) => (answer = r)));
    const { unmount, onRun } = renderPanel();
    await flush();
    unmount();
    answer(read({ output: "late", next_offset: 4, run: { output_bytes: 4 } }));
    await flush(POLL_MS * 3);
    expect(onRun).not.toHaveBeenCalled();
    expect(offsets()).toEqual([0]);
  });

  it("shows a failed read and keeps reading", async () => {
    waitFor_
      .mockResolvedValueOnce({ status: 1, error: "read the log: resource busy" } as Notification)
      .mockResolvedValue(read({ output: "ok", next_offset: 2, run: { output_bytes: 2 } }));
    renderPanel();
    await flush();
    expect(screen.getByText(/resource busy/)).toBeInTheDocument();
    await flush(POLL_MS);
    expect(offsets()).toEqual([0, 0]);
    expect(screen.queryByText(/resource busy/)).not.toBeInTheDocument();
    expect(screen.getByTestId("run-output")).toHaveTextContent("ok");
  });

  it("strips colours, also when a chunk ends inside an escape, and marks dropped output", async () => {
    waitFor_
      .mockResolvedValueOnce(read({ output: "\x1b[32mgreen\x1b[0", next_offset: 12, dropped_bytes: 4096, run: { output_bytes: 20 } }))
      .mockResolvedValueOnce(read({ output: "m plain <b>x</b>", next_offset: 20, run: { status: "exited", exit_code: 0, output_bytes: 20 } }));
    renderPanel();
    await flush();
    await flush(POLL_MS);
    const out = screen.getByTestId("run-output");
    expect(out.textContent).toBe("… 4096 bytes dropped" + "green plain <b>x</b>");
    // Text, never HTML.
    expect(out.querySelector("b")).toBeNull();
  });

  it("keeps only the tail of long output on the page, and says so", async () => {
    const line = "y".repeat(1023) + "\n";
    const big = line.repeat(300);
    waitFor_.mockResolvedValueOnce(read({ output: big, next_offset: big.length, run: { status: "exited", exit_code: 0, output_bytes: big.length } }));
    renderPanel();
    await flush();
    const text = screen.getByTestId("run-output").textContent ?? "";
    expect(text.length).toBeLessThanOrEqual(SHOWN_CHARS);
    expect(text.startsWith("y")).toBe(true);
    expect(screen.getByText(/Earlier output is hidden/)).toBeInTheDocument();
  });

  it("reads a long ended run from near its end", async () => {
    const size = SHOWN_CHARS * 4;
    waitFor_.mockResolvedValue(read({ output: "tail", next_offset: size, run: { status: "exited", exit_code: 0, output_bytes: size } }));
    renderPanel({ initial: { ...RUN, status: "exited", exit_code: 0, output_bytes: size } });
    await flush();
    expect(offsets()).toEqual([size - SHOWN_CHARS]);
    expect(screen.getByText(/Earlier output is hidden/)).toBeInTheDocument();
  });

  it("keeps a fast live run's reads 2 s apart, skipping ahead with a mark, and drains it once it ends", async () => {
    const CHUNK = 128 << 10;
    // Each read gets one capped chunk while the run is far ahead of it.
    let total = 0;
    waitFor_.mockImplementation(async () => {
      const body = api.calls.at(-1)?.body as { offset: number };
      total = body.offset + CHUNK + SHOWN_CHARS * 2;
      return read({ output: `line at ${body.offset}\n`, next_offset: body.offset + CHUNK, run: { output_bytes: total } });
    });
    renderPanel();
    await flush();
    expect(offsets()).toHaveLength(1);
    // Live: never read back to back, however far behind.
    await flush(POLL_MS - 1);
    expect(offsets()).toHaveLength(1);
    await flush(1);
    expect(offsets()).toHaveLength(2);
    // The second read starts past the gap: near the end, not at 128 KiB.
    expect(offsets()[1]).toBe(CHUNK + SHOWN_CHARS);
    const out = screen.getByTestId("run-output");
    // Output stays on the page, with where it skipped.
    expect(out).toHaveTextContent("line at 0");
    expect(out).toHaveTextContent(/bytes skipped/);
    // Once it ends, the rest is read at once and its last output shown.
    // It wrote more meanwhile: one more skip, then the last 256 KiB.
    const end = offsets()[1] + CHUNK * 4 + SHOWN_CHARS * 2;
    waitFor_.mockImplementation(async () => {
      const body = api.calls.at(-1)?.body as { offset: number };
      const next = Math.min(body.offset + CHUNK, end);
      return read({
        output: next === end ? "the very end\n" : "more\n",
        next_offset: next,
        run: { status: "exited", exit_code: 0, output_bytes: end, ended_at: "2026-12-14T10:01:00Z" },
      });
    });
    const before = offsets().length;
    // The next read finds it ended; the rest is read at once after it.
    await flush(POLL_MS);
    // Each drain read is a 0 ms timer (1 ms under fake timers).
    for (let i = 0; i < 6; i++) await flush(1);
    expect(offsets().length).toBeGreaterThan(before + 1);
    expect(out).toHaveTextContent("the very end");
    expect(out).toHaveTextContent("line at 0");
    const n = offsets().length;
    await flush(POLL_MS * 3);
    expect(offsets()).toHaveLength(n);
  });

  it("output no longer kept: shows the record of a run the agent no longer has, and stops reading", async () => {
    waitFor_.mockResolvedValue({ status: 1, error: "exec.get: no such run" } as Notification);
    renderPanel({ initial: { ...RUN, status: "exited", exit_code: 0, ended_at: "2026-12-14T10:00:04Z" } });
    await flush();
    expect(screen.getByText("The output of this run is no longer kept")).toBeInTheDocument();
    expect(screen.queryByText(/Can't read this run any more/)).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "php occ files:scan" })).toBeInTheDocument();
    expect(screen.getByText("Exit 0 · 4 s")).toBeInTheDocument();
    expect(screen.queryByText("No output.")).not.toBeInTheDocument();
    await flush(120_000);
    expect(offsets()).toEqual([0]);
  });

  it("reads nothing from an offline server and says why, then reads once it is back", async () => {
    waitFor_.mockResolvedValue(read({ output: "hi", next_offset: 2, run: { status: "exited", exit_code: 0, output_bytes: 2 } }));
    const { rerender } = renderPanel({ online: false });
    await flush(120_000);
    expect(screen.getByText("The server is offline, so the output can't be read")).toBeInTheDocument();
    expect(offsets()).toEqual([]);
    rerender(
      wrap(<RunOutputPanel serverId="srv-1" appId="a1" initial={RUN} online stopping={false} stopError="" canStop onStop={() => {}} onClose={() => {}} onRun={() => {}} />),
    );
    await flush();
    expect(offsets()).toEqual([0]);
    expect(screen.queryByText("The server is offline, so the output can't be read")).not.toBeInTheDocument();
  });

  it("shows who started the run and its variables, a secret by name only", () => {
    waitFor_.mockReturnValue(new Promise(() => {}));
    renderPanel({
      initial: {
        ...RUN,
        started_by: "mcp:Claude Code",
        started_by_user: "ana@example.com",
        variables: [
          { name: "USER", value: "ana", secret: false },
          { name: "PASS", secret: true },
        ],
      },
    });
    expect(screen.getByText("ana@example.com via Claude Code")).toBeInTheDocument();
    const vars = screen.getByRole("list", { name: "Variables" });
    expect(vars).toHaveTextContent("USER=ana");
    expect(vars).toHaveTextContent("PASS (secret)");
  });

  it("cuts a long variable value it shows", () => {
    waitFor_.mockReturnValue(new Promise(() => {}));
    renderPanel({ initial: { ...RUN, variables: [{ name: "BIG", value: "v".repeat(5000), secret: false }] } });
    const shown = screen.getByRole("list", { name: "Variables" }).textContent ?? "";
    expect(shown.length).toBeLessThan(200);
    expect(shown.endsWith("…")).toBe(true);
  });

  it("stops reading a run the API refuses, and says so", async () => {
    for (const status of [401, 403, 404]) {
      api = fakeAPI({ "/api/v1/app/exec/get-run": Object.assign(new Error("refused " + status), { status }) });
      const panel = renderPanel();
      await flush();
      expect(screen.getByText(new RegExp("Can't read this run any more: refused " + status))).toBeInTheDocument();
      await flush(120_000);
      expect(offsets()).toEqual([0]);
      panel.unmount();
    }
  });

  it("keeps reading after a 400 the API answers for a failed dispatch, and goes on with the output", async () => {
    let refuse = true;
    api = fakeAPI({
      "/api/v1/app/exec/get-run": () => (refuse ? Object.assign(new Error("failed to read run"), { status: 400 }) : { request_id: "g" }),
    });
    waitFor_.mockResolvedValue(read({ output: "back\n", next_offset: 5, run: { output_bytes: 5 } }));
    renderPanel();
    await flush();
    expect(screen.getByText(/failed to read run/)).toBeInTheDocument();
    expect(screen.queryByText(/Can't read this run any more/)).not.toBeInTheDocument();
    await flush(POLL_MS);
    expect(offsets()).toEqual([0, 0]);
    refuse = false;
    await flush(POLL_MS * 2);
    expect(offsets()).toEqual([0, 0, 0]);
    expect(screen.getByTestId("run-output")).toHaveTextContent("back");
    expect(screen.queryByText(/failed to read run/)).not.toBeInTheDocument();
  });

  it("lets the keyboard reach the output to scroll it", () => {
    waitFor_.mockReturnValue(new Promise(() => {}));
    renderPanel();
    const box = screen.getByRole("region", { name: "Output text" });
    expect(box).toHaveAttribute("tabindex", "0");
  });

  it("waits longer after each failed read in a row", async () => {
    waitFor_.mockResolvedValue({ status: 1, error: "the agent is busy" } as Notification);
    renderPanel();
    await flush();
    await flush(POLL_MS);
    expect(offsets()).toHaveLength(2);
    await flush(POLL_MS);
    expect(offsets()).toHaveLength(2);
    await flush(POLL_MS);
    expect(offsets()).toHaveLength(3);
    // Then 8 s, 16 s and 30 s (the cap) apart: at 14, 30 and 60 s.
    await flush(60_000);
    expect(offsets()).toHaveLength(6);
    // Now at 66 s: the next is at 90 s.
    await flush(23_000);
    expect(offsets()).toHaveLength(6);
    await flush(1_000);
    expect(offsets()).toHaveLength(7);
  });

  it("offers Stop while live, and says Stopping while a stop runs", () => {
    waitFor_.mockReturnValue(new Promise(() => {}));
    const onStop = vi.fn();
    const { rerender } = renderPanel({ onStop });
    screen.getByRole("button", { name: "Stop" }).click();
    expect(onStop).toHaveBeenCalled();
    rerender(
      wrap(
        <RunOutputPanel serverId="srv-1" appId="a1" initial={RUN} stopping stopError="kill failed: no such process" canStop onStop={onStop} onClose={() => {}} onRun={() => {}} />,
      ),
    );
    expect(screen.getByRole("button", { name: "Stopping…" })).toBeDisabled();
    expect(screen.getByText(/kill failed: no such process/)).toBeInTheDocument();
  });

  it("shows no stop note beside a run that reads ended", () => {
    waitFor_.mockReturnValue(new Promise(() => {}));
    renderPanel({ initial: { ...RUN, status: "stopped", ended_at: "2026-12-14T10:01:00Z" }, stopError: "kill failed: no such process" });
    expect(screen.queryByText(/kill failed: no such process/)).not.toBeInTheDocument();
  });
});
