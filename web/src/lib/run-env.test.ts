import { describe, expect, it, vi } from "vitest";

const encryptSecret = vi.hoisted(() => vi.fn(async (plain: string, key: string) => `ct(${key}):${plain.length}`));
vi.mock("@/lib/ecies", () => ({ encryptSecret }));

import {
  commandRows,
  encryptEnv,
  envError,
  envRowError,
  envWarnings,
  inputKey,
  missingRows,
  nextRev,
  placeholders,
  sentRows,
  withRows,
  type EnvRow,
} from "@/lib/run-env";

const row = (over: Partial<EnvRow>): EnvRow => ({ id: over.name ?? "r", name: "", value: "", secret: false, rev: nextRev(), ...over });

describe("run-env", () => {
  it("hands out a new rev each time", () => {
    const a = nextRev();
    const b = nextRev();
    expect(b).toBeGreaterThan(a);
  });

  it("checks a row's name as the agent does", () => {
    const ok = row({ name: "DB_PASS", value: "x" });
    expect(envRowError([ok], ok)).toBe("");
    const cases: [string, RegExp][] = [
      ["db_pass", /A-Z/],
      ["1ABC", /A-Z/],
      ["A-B", /A-Z/],
      ["WF_TOKEN", /reserved/],
      ["COMPOSE_PROJECT_NAME", /reserved/],
      ["A".repeat(129), /128/],
    ];
    for (const [name, want] of cases) {
      const r = row({ name, value: "x" });
      expect(envRowError([r], r), name).toMatch(want);
    }
    expect(envRowError([], row({ name: "A".repeat(128), value: "x" }))).toBe("");
  });

  it("asks for a name once the row has a value, and leaves a blank row alone", () => {
    const blank = row({});
    expect(envRowError([blank], blank)).toBe("");
    const unnamed = row({ value: "x" });
    expect(envRowError([unnamed], unnamed)).toMatch(/name/i);
  });

  it("asks for a secret's value", () => {
    const r = row({ name: "PASS", secret: true });
    expect(envRowError([r], r)).toMatch(/value/i);
  });

  it("refuses a name given twice, on the second row only", () => {
    const a = row({ id: "a", name: "USER", value: "x" });
    const b = row({ id: "b", name: "USER", value: "y" });
    expect(envRowError([a, b], a)).toBe("");
    expect(envRowError([a, b], b)).toMatch(/twice/);
  });

  it("refuses a NUL byte", () => {
    const r = row({ name: "A", value: "x\u0000y" });
    expect(envRowError([r], r)).toMatch(/NUL/);
  });

  it("bounds the rows and their bytes", () => {
    const many = Array.from({ length: 51 }, (_, i) => row({ id: String(i), name: `V${i}`, value: "x" }));
    expect(envError(many)).toMatch(/50/);
    expect(envError(many.slice(0, 50))).toBe("");
    // UTF-8 bytes count, not string length: "é" is two.
    // "BIG" (3) + 32766 × 2 + 1 = 65536.
    const big = row({ name: "BIG", value: "é".repeat(32766) + "x" });
    expect(envError([big])).toBe("");
    const over = row({ name: "BIG", value: "é".repeat(32766) + "xx" });
    expect(envError([over])).toMatch(/64 KiB/);
  });

  it("sends only the rows with a name", () => {
    const rows = [row({ id: "1" }), row({ id: "2", name: "A", value: "1" })];
    expect(sentRows(rows).map((r) => r.name)).toEqual(["A"]);
  });

  it("finds {NAME} placeholders as the agent does, in order, once", () => {
    expect(placeholders(["mysql", "-p{DB_PASS}", "{USER}", "{DB_PASS}", "{lower}", "awk", "{print $1}", "{_X}", "{A1_B}"])).toEqual([
      "DB_PASS",
      "USER",
      "A1_B",
    ]);
  });

  it("warns about a secret in the command line and an undefined placeholder", () => {
    const rows = [row({ id: "1", name: "PASS", value: "s3cret", secret: true }), row({ id: "2", name: "USER", value: "ana" })];
    const w = envWarnings(["psql", "-U", "{USER}", "--password={PASS}", "{HOST}"], rows);
    expect(w).toHaveLength(2);
    expect(w[0]).toMatch(/\{PASS\}.*process list/);
    expect(w[1]).toMatch(/\{HOST\}/);
    expect(w.join(" ")).not.toContain("s3cret");
    expect(envWarnings(["ls"], rows)).toEqual([]);
  });

  it("asks for the names no row defines and the secrets without a value, never a reserved name", () => {
    const rows = [row({ name: "USER", value: "ana" }), row({ name: "PASS", secret: true }), row({ name: "EMPTY" })];
    const missing = missingRows(["{USER}", "{HOST}", "{WF_X}", "{EMPTY}", "{HOST}", "{print $1}"], rows);
    expect(missing.map((r) => [r.name, r.secret, r.value])).toEqual([
      ["HOST", true, ""],
      ["PASS", true, ""],
    ]);
    const filled = missing.map((r) => ({ ...r, value: "x" }));
    expect(withRows(rows, filled).map((r) => [r.name, r.value])).toEqual([
      ["USER", "ana"],
      ["PASS", "x"],
      ["EMPTY", ""],
      ["HOST", "x"],
    ]);
    expect(missingRows(["{HOST}"], withRows(rows, filled))).toEqual([]);
  });

  it("drops the popup's rows once the command no longer uses them, never the user's", () => {
    const rows = [row({ name: "MINE", value: "1" }), row({ name: "HOST", value: "db", asked: true })];
    expect(commandRows(["ls"], rows).map((r) => r.name)).toEqual(["MINE"]);
    expect(commandRows(["{HOST}"], rows)).toEqual(rows);
  });

  it("keys the input without a secret's value: by name and rev", () => {
    const secret = row({ id: "1", name: "PASS", value: "hunter2", secret: true });
    const req = { service: "app", argv: ["ls"], env: [{ name: "PASS", secret: true }] };
    const key = inputKey(req, [secret]);
    expect(key).not.toContain("hunter2");
    expect(inputKey(req, [secret])).toBe(key);
    // An edit takes a new rev: a new key, even back to the same value.
    expect(inputKey(req, [{ ...secret, rev: nextRev() }])).not.toBe(key);
    // A plain change of the request is a new key too.
    expect(inputKey({ ...req, argv: ["ls", "-l"] }, [secret])).not.toBe(key);
  });

  it("encrypts the secret values only", async () => {
    encryptSecret.mockClear();
    const out = await encryptEnv(
      [row({ id: "1", name: "USER", value: "ana" }), row({ id: "2", name: "PASS", value: "hunter2", secret: true }), row({ id: "3" })],
      "K1",
    );
    expect(out).toEqual([
      { name: "USER", value: "ana", secret: false },
      { name: "PASS", value: "ct(K1):7", secret: true },
    ]);
    expect(encryptSecret).toHaveBeenCalledTimes(1);
  });
});
