import { useState } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { RunEnvFields } from "@/components/runs/run-env-fields";
import type { EnvRow } from "@/lib/run-env";

// seen holds the rows as last changed.
const seen: { rows: EnvRow[] } = { rows: [] };
function Harness({ initial = [] }: { initial?: EnvRow[] }) {
  const [rows, setRows] = useState<EnvRow[]>(initial);
  return (
    <RunEnvFields
      idPrefix="t"
      rows={rows}
      onChange={(next) => {
        seen.rows = next;
        setRows(next);
      }}
    />
  );
}

describe("RunEnvFields", () => {
  it("adds a row, takes a name and a value, and removes it", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Add variable" }));
    await user.type(screen.getByLabelText("Variable name"), "USER");
    await user.type(screen.getByLabelText("Variable value"), "ana");
    expect(seen.rows).toMatchObject([{ name: "USER", value: "ana", secret: false }]);
    await user.click(screen.getByRole("button", { name: "Remove USER" }));
    expect(seen.rows).toEqual([]);
  });

  it("masks a secret's value and takes a new rev on every edit", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Add variable" }));
    await user.type(screen.getByLabelText("Variable name"), "PASS");
    await user.click(screen.getByRole("switch", { name: "Secret" }));
    const value = screen.getByLabelText("Variable value");
    expect(value).toHaveAttribute("type", "password");
    expect(value).toHaveAttribute("autocomplete", "new-password");
    await user.type(value, "x");
    const rev = seen.rows[0].rev;
    await user.type(value, "{Backspace}x");
    expect(seen.rows[0].value).toBe("x");
    expect(seen.rows[0].rev).not.toBe(rev);
  });

  it("keeps the remove button on a line with the Secret switch", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Add variable" }));
    const remove = screen.getByRole("button", { name: "Remove variable" });
    expect(remove.parentElement).toContainElement(screen.getByRole("switch", { name: "Secret" }));
    expect(remove.parentElement).toHaveClass("shrink-0");
  });

  it("asks quietly for a secret the form cleared, and in red once the row is touched", async () => {
    const user = userEvent.setup();
    render(<Harness initial={[{ id: "r1", rev: 1, name: "PASS", value: "", secret: true, cleared: true }]} />);
    const value = screen.getByLabelText("Variable value");
    expect(screen.queryByText("Enter the secret's value.")).not.toBeInTheDocument();
    const hint = screen.getByText("Enter the secret's value again to run.");
    expect(hint).not.toHaveClass("text-destructive");
    const name = screen.getByLabelText("Variable name");
    expect(name).not.toHaveAttribute("aria-invalid", "true");
    await user.type(value, "x{Backspace}");
    expect(seen.rows[0].cleared).toBeFalsy();
    expect(screen.getByText("Enter the secret's value.")).toHaveClass("text-destructive");
    expect(name).toHaveAttribute("aria-invalid", "true");
  });

  it("says what is wrong with a row", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Add variable" }));
    await user.type(screen.getByLabelText("Variable name"), "WF_X");
    expect(screen.getByText("WF_ names and COMPOSE_PROJECT_NAME are reserved.")).toBeInTheDocument();
  });

  it("stops adding at 50 rows", () => {
    const rows = Array.from({ length: 50 }, (_, i): EnvRow => ({ id: String(i), name: `V${i}`, value: "", secret: false, rev: i }));
    render(<Harness initial={rows} />);
    expect(screen.getByRole("button", { name: "Add variable" })).toBeDisabled();
  });
});
