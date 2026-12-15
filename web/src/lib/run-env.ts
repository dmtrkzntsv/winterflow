// A raw run's variables (the Commands tab's "Add variable" rows): the
// checks the agent makes (command.ValidateEnv, ValidatePlainEnv), the
// warnings the form shows, and the key that tells unchanged input from new
// without holding a secret's value.
import { encryptSecret } from "@/lib/ecies";
import { newUUID } from "@/lib/uuid";

// EnvRow is one variable row. rev changes on every edit, so a held start
// is matched by it and never by a secret's value.
// cleared: the form emptied the secret's value after a start (asked for
// again quietly until the row is edited).
export type EnvRow = { id: string; name: string; value: string; secret: boolean; rev: number; cleared?: boolean };

// The agent's bounds (xwinterflow.MaxEnvEntries, MaxEnvBytes, the name's).
export const MAX_ENV_ROWS = 50;
const MAX_ENV_BYTES = 64 << 10;
const MAX_NAME_BYTES = 128;
const NAME_RE = /^[A-Z][A-Z0-9_]*$/;
// PLACEHOLDER_RE is a {NAME} in a raw run's argv (command envPlaceholderRE).
const PLACEHOLDER_RE = /\{([A-Z][A-Z0-9_]*)\}/g;

let rev = 0;

// nextRev is a new revision, unique in the page's life: a row or a secret
// field takes one when made and on every edit.
export function nextRev(): number {
  return ++rev;
}

// newEnvRow is an empty row with a fresh id and rev.
export function newEnvRow(): EnvRow {
  return { id: newUUID(), name: "", value: "", secret: false, rev: nextRev() };
}

const utf8 = new TextEncoder();

// blank: a row with neither name nor value is left out.
const blank = (r: EnvRow) => r.name === "" && r.value === "";

// sentRows are the rows a start sends.
export function sentRows(rows: EnvRow[]): EnvRow[] {
  return rows.filter((r) => !blank(r));
}

// SECRET_MISSING: a secret row without a value.
export const SECRET_MISSING = "Enter the secret's value.";

// envRowError is what is wrong with one row ("" when nothing).
export function envRowError(rows: EnvRow[], row: EnvRow): string {
  if (blank(row)) return "";
  const name = row.name;
  if (name === "") return "Enter a name.";
  if (!NAME_RE.test(name)) return "Use A-Z, 0-9 and _, starting with a letter.";
  if (name.length > MAX_NAME_BYTES) return `At most ${MAX_NAME_BYTES} characters.`;
  if (name === "COMPOSE_PROJECT_NAME" || name.startsWith("WF_")) return "WF_ names and COMPOSE_PROJECT_NAME are reserved.";
  const first = rows.find((r) => r.name === name);
  if (first && first.id !== row.id) return "This name is given twice.";
  if (row.value.includes("\u0000")) return "The value can't hold a NUL byte.";
  if (row.secret && row.value === "") return SECRET_MISSING;
  return "";
}

// envError is what is wrong with the rows as a whole ("" when nothing).
export function envError(rows: EnvRow[]): string {
  const sent = sentRows(rows);
  if (sent.length > MAX_ENV_ROWS) return `At most ${MAX_ENV_ROWS} variables.`;
  const bytes = sent.reduce((n, r) => n + utf8.encode(r.name).length + utf8.encode(r.value).length, 0);
  if (bytes > MAX_ENV_BYTES) return "The variables are over 64 KiB in all.";
  return "";
}

// placeholders are the {NAME}s in argv, in order, each once.
export function placeholders(argv: string[]): string[] {
  const out: string[] = [];
  for (const a of argv) {
    for (const m of a.matchAll(PLACEHOLDER_RE)) if (!out.includes(m[1])) out.push(m[1]);
  }
  return out;
}

// secretInArgv is the warning for a secret put in the command line.
export function secretInArgv(name: string): string {
  return `{${name}} puts a secret in the command line: it shows in the server's process list while the command runs. Where the tool reads an environment variable, that is safer.`;
}

// envWarnings are the form's warnings (they never block): a secret used
// as {NAME}, and a {NAME} no row defines (it runs as typed).
export function envWarnings(argv: string[], rows: EnvRow[]): string[] {
  const out: string[] = [];
  const names = placeholders(argv);
  const sent = sentRows(rows);
  for (const n of names) if (sent.some((r) => r.secret && r.name === n)) out.push(secretInArgv(n));
  for (const n of names) {
    if (!sent.some((r) => r.name === n)) out.push(`No variable defines {${n}}: it is passed as typed.`);
  }
  return out;
}

// inputKey keys a start's input for the retry of one whose outcome is
// unknown. req holds no secret value; each secret counts by name and rev.
export function inputKey(req: unknown, secrets: EnvRow[]): string {
  return JSON.stringify([req, secrets.map((s) => [s.name, s.rev])]);
}

// encryptEnv is the env a start sends: plain values as typed, secrets
// encrypted for the server's key.
export async function encryptEnv(rows: EnvRow[], publicKey: string): Promise<{ name: string; value: string; secret: boolean }[]> {
  return Promise.all(
    sentRows(rows).map(async (r) => ({ name: r.name, value: r.secret ? await encryptSecret(r.value, publicKey) : r.value, secret: r.secret })),
  );
}

// encryptSecrets is a declared command's secrets: each field with a value,
// by parameter name, encrypted for the server's key. An empty one is left
// out (the agent reads it as no value).
export async function encryptSecrets(fields: EnvRow[], publicKey: string): Promise<Record<string, string>> {
  const given = fields.filter((f) => f.value !== "");
  return Object.fromEntries(await Promise.all(given.map(async (f) => [f.name, await encryptSecret(f.value, publicKey)] as const)));
}
