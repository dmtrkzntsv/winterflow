import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { RunRow } from "@/components/runs/run-row";
import { RowList } from "@/components/section";
import type { Run } from "@/lib/app-commands";

const RUN: Run = {
  run_id: "r1",
  app_id: "a1",
  service: "app",
  command: "",
  argv: ["psql", "-U", "app"],
  status: "exited",
  exit_code: 2,
  started_at: "2026-12-15T10:00:00Z",
  ended_at: "2026-12-15T10:00:01Z",
  timeout_seconds: 300,
  output_bytes: 0,
  truncated: false,
  output_lost: false,
  started_by: "mcp:Claude Code",
  started_by_user: "ana@example.com",
};
const NOW = Date.parse("2026-12-15T10:05:00Z");

function renderRow(props: Partial<Parameters<typeof RunRow>[0]>) {
  return render(
    <RowList>
      <RunRow run={RUN} title="psql -U app" now={NOW} onView={() => {}} {...props} />
    </RowList>,
  );
}

describe("RunRow", () => {
  it("shows the command, its outcome, running time and who", () => {
    renderRow({});
    const row = screen.getByTestId("run-r1");
    expect(within(row).getByText("psql -U app")).toBeInTheDocument();
    expect(within(row).getByText("Exit 2 · 1 s · ana@example.com via Claude Code")).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
  });

  it("offers Stop on a live run, and View", async () => {
    const user = userEvent.setup();
    const onStop = vi.fn();
    const onView = vi.fn();
    renderRow({ run: { ...RUN, status: "running", exit_code: null, ended_at: null }, canStop: true, onStop, onView });
    await user.click(screen.getByRole("button", { name: "Stop psql -U app" }));
    await user.click(screen.getByRole("button", { name: "View psql -U app" }));
    expect(onStop).toHaveBeenCalledOnce();
    expect(onView).toHaveBeenCalledOnce();
  });

  it("lets its status line wrap on a phone, not on a wider screen", () => {
    renderRow({ place: "Shop · Beta", offline: true, run: { ...RUN, status: "running", exit_code: null, ended_at: null } });
    const line = screen.getByText(/Running when the server went offline/);
    expect(line).toHaveClass("max-sm:whitespace-normal");
    expect(line).not.toHaveClass("whitespace-normal");
  });

  it("shows a stop's note beside a live run only", () => {
    const { unmount } = renderRow({ run: { ...RUN, status: "running", exit_code: null, ended_at: null }, stopError: "kill failed" });
    expect(screen.getByText(/kill failed/)).toBeInTheDocument();
    unmount();
    renderRow({ stopError: "kill failed" });
    expect(screen.queryByText(/kill failed/)).not.toBeInTheDocument();
  });

  it("takes a test id of its own", () => {
    renderRow({ testId: "run-s1-r1" });
    expect(screen.getByTestId("run-s1-r1")).toBeInTheDocument();
  });

  it("says a live run on an offline server was running when it went offline, without Stop", () => {
    renderRow({ run: { ...RUN, status: "running", exit_code: null, ended_at: null }, canStop: true, offline: true });
    expect(screen.getByText(/^Running when the server went offline/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Stop/ })).not.toBeInTheDocument();
  });
});
