// App commands (the Commands tab) and the server's command settings: the
// wire types (internal/domain/command/exec.go, xwinterflow/commands.go) and
// the six API calls. Every call but get-settings answers 202 + request_id
// and its result arrives over SSE (waitFor); get-settings is a plain read
// of the API's copy.
import { apiBase } from "@/config";
import { AppStatusCode } from "@/context/apps-context-base";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { ApiError, apiFetch, createJsonClient, dispatchCommand, jsonPost, readApiError } from "@/lib/api";
import type { ContainerStatusWire } from "@/lib/app-status";
import { matchesPattern } from "@/lib/declared-variables";
import type { StatusTone } from "@/lib/status";

// CommandParam is one parameter of a declared command.
export type CommandParam = {
  name: string;
  description?: string;
  default?: string;
  pattern?: string;
  required: boolean;
  // secret: a masked field, sent encrypted in secrets, never in params.
  secret?: boolean;
};

// CommandEnv is one env entry of a declared command: {param} in value.
export type CommandEnv = { name: string; value: string };

// DeclaredCommand is one x-winterflow.commands entry (app.get's commands).
export type DeclaredCommand = {
  name: string;
  label?: string;
  description?: string;
  service: string;
  user?: string;
  workdir?: string;
  argv: string[] | null;
  timeout_seconds?: number;
  confirm: boolean;
  params: CommandParam[] | null;
  env?: CommandEnv[];
};

export type RunStatus = "starting" | "running" | "exited" | "timed_out" | "stopped" | "lost";

// Run is a run's record.
export type Run = {
  run_id: string;
  app_id: string;
  service: string;
  command: string; // the declared command's name; "" for a free-form run
  argv: string[] | null;
  argv_truncated?: boolean;
  user?: string;
  workdir?: string;
  status: RunStatus;
  exit_code: number | null;
  started_at: string;
  ended_at: string | null;
  timeout_seconds: number;
  output_bytes: number;
  truncated: boolean;
  output_lost: boolean;
  started_by: string;
  // started_by_user names the signed-in person (older records: absent).
  started_by_user?: string;
  error?: string;
  // variables: a raw run's env or a declared run's resolved env, secrets
  // by name only.
  variables?: RunVariable[];
};

// RunVariable is a variable as a run's record keeps it: a secret has no
// value.
export type RunVariable = { name: string; value?: string; secret: boolean };

// HistoryRun is a run as the API's history keeps it (argv cut to 512
// bytes, each variable value to 256).
export type HistoryRun = Run & { server_id: string };

// RunRead is a run's record and one output chunk from an offset. Offsets
// count raw bytes: the next read starts at next_offset, never at a string
// length.
export type RunRead = {
  run: Run;
  output: string;
  next_offset: number;
  dropped_bytes: number;
};

export type ExecSettings = {
  timeout_seconds: number;
  output_bytes: number;
  per_app: number;
  per_server: number;
};

// RunList is an app's kept runs (newest first) with the server's limits
// and how many runs are live.
export type RunList = {
  runs: Run[] | null;
  limits: ExecSettings;
  running_app: number;
  running_server: number;
};

export type ServerSettings = { exec: ExecSettings };

export type CachedSettings = {
  settings: ServerSettings;
  // When the agent last reported them; null: never (the defaults).
  updated_at: string | null;
};

export type SavedSettings = { settings: ServerSettings; warning?: string };

// The bounds of the exec settings (command.MaxExec*, MinExecOutputBytes).
export const EXEC_LIMITS = {
  timeout: { min: 1, max: 86400 },
  output: { min: 64 << 10, max: 64 << 20 },
  perApp: { min: 1, max: 50 },
  perServer: { min: 1, max: 50 },
} as const;

// RunRequest starts a declared command (command + params) or a free-form
// one (service + argv); never both, and never user or workdir with a
// declared command.
export type RunRequest =
  | { run_id: string; command: string; params?: Record<string, string>; secrets?: Record<string, string> }
  | { run_id: string; service: string; argv: string[]; env?: { name: string; value: string; secret: boolean }[] };

// Client waits, each a little past the API's own: a start up to 2 minutes,
// a stop up to 4 (the agent answers within about 3.5, a wait for a kill
// helper slot included).
const START_WAIT_MS = 130_000;
const STOP_WAIT_MS = 250_000;
// A read is short: one lost answer must not hold the panel's next read.
const READ_WAIT_MS = 20_000;

type WaitFor = Parameters<typeof dispatchCommand>[0];

const appBody = (serverId: string, appId: string) => ({ server_id: serverId, app_id: appId });

// A stop whose outcome is unknown (no answer in time, the request broke)
// is looked for in the agent's run list: STOP_NO_ANSWER while the run reads
// live there, STOP_UNCONFIRMED when the list could not be read. Neither is a
// failure, so neither reads "Couldn't stop" (see stopErrorPrefix).
export const STOP_NO_ANSWER = "No answer from the server: the stop may still be under way.";
export const STOP_UNCONFIRMED = "The stop could not be confirmed: check the run again.";

// stopErrorPrefix is what goes before a stop's error: nothing before the
// notes above.
export function stopErrorPrefix(text: string): string {
  return text === STOP_NO_ANSWER || text === STOP_UNCONFIRMED ? "" : "Couldn't stop: ";
}

export function isLive(run: Pick<Run, "status">): boolean {
  return run.status === "starting" || run.status === "running";
}

// atLeastAsFar: record a of a run is at least as far as record b. An ended
// record wins over a live one whatever their output; between two of the
// same liveness the one with more output (or as much) is.
export function atLeastAsFar(a: Pick<Run, "status" | "output_bytes">, b: Pick<Run, "status" | "output_bytes">): boolean {
  if (isLive(a) !== isLive(b)) return !isLive(a);
  return a.output_bytes >= b.output_bytes;
}

// runCommand starts a run. A refusal carries its HTTP status (an
// ApiError), a failed result is an AgentFailure: see startRefused.
export async function runCommand(waitFor: WaitFor, serverId: string, appId: string, req: RunRequest, onAccepted?: (ref: string) => void): Promise<Run> {
  const res = await apiFetch(`${apiBase}/api/v1/app/exec/run`, jsonPost({ ...appBody(serverId, appId), ...req }));
  if (!res.ok) throw new ApiError((await readApiError(res)).message, res.status);
  const ref = ((await res.json()) as { data?: { request_id?: string } }).data?.request_id;
  if (!ref) throw new Error("No request id");
  onAccepted?.(ref);
  const result = await waitFor(ref, START_WAIT_MS);
  if (result.status && result.status !== 0) throw new AgentFailure(result.error || "Couldn't run the command");
  return result.payload as Run;
}

// AgentFailure is a command the agent ran and answered with an error (or
// that a hub answered for it: see DELIVERY_FAILED).
export class AgentFailure extends Error {}

// DELIVERY_FAILED is the failure a hub answers for a command it could not
// hand to the agent (bus.ErrDeliveryFailed, internal/infra/transport/bus):
// the agent may have it all the same.
export const DELIVERY_FAILED = "failed to deliver command to agent";

// RUN_UNSURE begins the agent's failure for a start whose run id it knows
// but whose record it could not read (command.ExecRunUnsure): not a
// refusal.
export const RUN_UNSURE = "the run's record could not be read; the command may have started";

// RUN_GONE begins the agent's failure for a start whose call failed and
// whose exec Docker then no longer knew (command.ExecRunGone): it may have
// run, so not a refusal.
export const RUN_GONE = "Docker no longer knows this command; it may have started";

// START_UNSURE are the agent's failures that may have started the command.
const START_UNSURE = [RUN_UNSURE, RUN_GONE];

// startRefused tells a start that surely started nothing from one whose
// outcome is unknown. Refused: the API's 4xx (it answers one only before
// anything was sent: a bad request, an agent too old, signed out, not
// allowed) or the agent's own failure, which it answers only for a start
// that launched no process (but START_UNSURE). Anything else may have
// reached the agent: a 5xx (the API's 503 is a dispatch that failed perhaps
// after the publish), the hub's DELIVERY_FAILED, the agent's RUN_UNSURE or
// RUN_GONE, no answer in time, a broken connection. Its run id must be kept
// for the retry (the agent never starts one twice), while a refused start's
// must not (its id may keep a lost record).
export function startRefused(e: unknown): boolean {
  if (e instanceof ApiError) return e.status < 500;
  if (e instanceof AgentFailure) return e.message !== DELIVERY_FAILED && !START_UNSURE.some((p) => e.message.startsWith(p));
  return false;
}

// getRun reads a run from offset. A refusal carries its HTTP status (an
// ApiError), an agent failure is an AgentFailure: see isRunGone.
export async function getRun(waitFor: WaitFor, serverId: string, appId: string, runId: string, offset: number): Promise<RunRead> {
  const res = await apiFetch(`${apiBase}/api/v1/app/exec/get-run`, jsonPost({ ...appBody(serverId, appId), run_id: runId, offset }));
  if (!res.ok) throw new ApiError((await readApiError(res)).message, res.status);
  const ref = ((await res.json()) as { data?: { request_id?: string } }).data?.request_id;
  if (!ref) throw new Error("No request id");
  const result = await waitFor(ref, READ_WAIT_MS);
  if (result.status && result.status !== 0) throw new AgentFailure(result.error || "Couldn't read the run");
  return result.payload as RunRead;
}

// isRunGone tells a read that will never work (signed out, not allowed,
// not found: 401, 403, 404; or the agent has no such run any more) from a
// temporary one, worth reading again: anything else, a 400 included (the
// API answers a failed dispatch, such as no hub during a restart, with 400).
export function isRunGone(e: unknown): boolean {
  if (e instanceof ApiError) return e.status === 401 || e.status === 403 || e.status === 404;
  return e instanceof AgentFailure && /no such run/i.test(e.message);
}

export async function stopRun(waitFor: WaitFor, serverId: string, appId: string, runId: string): Promise<Run> {
  return (await dispatchCommand(waitFor, `${apiBase}/api/v1/app/exec/stop-run`, jsonPost({ ...appBody(serverId, appId), run_id: runId }), {
    timeoutMs: STOP_WAIT_MS,
  })) as Run;
}

// stopUnknown: a stop that failed with e may have reached the agent all
// the same (no answer in time, a broken connection, or a hub that could not
// tell whether it delivered it), so the run has to be looked up.
export function stopUnknown(e: unknown): boolean {
  return e instanceof WaitTimeoutError || e instanceof TypeError || (e instanceof Error && e.message === DELIVERY_FAILED);
}

export async function getRuns(waitFor: WaitFor, serverId: string, appId: string): Promise<RunList> {
  const q = new URLSearchParams(appBody(serverId, appId));
  return (await dispatchCommand(waitFor, `${apiBase}/api/v1/app/exec/get-runs?${q}`, { method: "GET" })) as RunList;
}

// HISTORY_WAIT_MS bounds one history read: a hung read must not hold the
// next.
const HISTORY_WAIT_MS = 20_000;

// getRunHistory reads one page of the API's stored runs (no agent asked):
// live ones (live) or ended ones, newest first.
export async function getRunHistory(
  f: { serverId?: string; appId?: string; live: boolean; cursor?: string; limit?: number },
  signal?: AbortSignal,
): Promise<{ runs: HistoryRun[]; next_cursor: string }> {
  const q = new URLSearchParams();
  if (f.serverId) q.set("server_id", f.serverId);
  if (f.appId) q.set("app_id", f.appId);
  q.set("live", String(f.live));
  if (f.cursor) q.set("cursor", f.cursor);
  if (f.limit) q.set("limit", String(f.limit));
  const ctl = new AbortController();
  const stop = () => ctl.abort();
  signal?.addEventListener("abort", stop);
  const timer = setTimeout(stop, HISTORY_WAIT_MS);
  try {
    const out = await createJsonClient(apiBase).call<{ runs: HistoryRun[] | null; next_cursor: string }>(
      `/api/v1/app/exec/get-history?${q}`,
      { signal: ctl.signal },
    );
    return { runs: out.runs ?? [], next_cursor: out.next_cursor ?? "" };
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener("abort", stop);
  }
}

// NO_KEY_TEXT: the server's agent never reported its key.
export const NO_KEY_TEXT = "This server has no encryption key yet, so secrets can't be sent";

// getPublicKey reads the server's ECIES public key, to encrypt a run's
// secrets for its agent.
export async function getPublicKey(serverId: string): Promise<string> {
  const path = `/api/v1/server/get-public-key?server_id=${encodeURIComponent(serverId)}`;
  let key = "";
  try {
    key = (await createJsonClient(apiBase).call<{ public_key?: string }>(path)).public_key ?? "";
  } catch (e) {
    if (e instanceof ApiError && /public key unavailable/i.test(e.message)) throw new Error(NO_KEY_TEXT);
    throw e;
  }
  if (!key) throw new Error(NO_KEY_TEXT);
  return key;
}

// runWho names who started a run: the person, and the MCP client they used
// ("ana@example.com via Claude Code"). Older records, without the person,
// read as they are.
export function runWho(run: Pick<Run, "started_by" | "started_by_user">): string {
  const user = run.started_by_user;
  if (!user) return run.started_by;
  if (run.started_by.startsWith("mcp:")) {
    const client = run.started_by.slice(4);
    return `${user} via ${client === "session" || client === "" ? "MCP" : client}`;
  }
  return user;
}

export async function getSettings(serverId: string): Promise<CachedSettings> {
  return createJsonClient(apiBase).call<CachedSettings>(`/api/v1/server/get-settings?server_id=${encodeURIComponent(serverId)}`);
}

export async function updateSettings(waitFor: WaitFor, serverId: string, exec: ExecSettings): Promise<SavedSettings> {
  return (await dispatchCommand(waitFor, `${apiBase}/api/v1/server/update-settings`, jsonPost({ server_id: serverId, exec }))) as SavedSettings;
}

// formatDuration reads seconds as "42 s", "5 min", "1 h 30 min".
export function formatDuration(totalSeconds: number): string {
  const s = Math.max(0, Math.round(totalSeconds));
  if (s < 60) return `${s} s`;
  if (s < 3600) {
    const m = Math.floor(s / 60);
    const rest = s % 60;
    return rest ? `${m} min ${rest} s` : `${m} min`;
  }
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  return m ? `${h} h ${m} min` : `${h} h`;
}

// formatBytes reads a byte count as "512 B", "64 KiB", "1 MiB", "1.5 MiB".
export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB"];
  let v = n / 1024;
  let u = 0;
  while (v >= 1024 && u < units.length - 1) {
    v /= 1024;
    u++;
  }
  return `${Number.isInteger(v) ? v : v.toFixed(1)} ${units[u]}`;
}

// canRunCommands: the app has a container a command can run in. The agent
// runs one only in a running container, never a `compose run` one-off, so
// an Idle, Restarting or Problematic app counts only through a service
// container that reads Active. With no container list in the report, the
// app's own status decides.
export function canRunCommands(
  status: number | undefined,
  containers: Pick<ContainerStatusWire, "status_code" | "one_off">[] | undefined,
): boolean {
  if (containers && containers.length > 0) return containers.some((c) => c.status_code === AppStatusCode.Active && !c.one_off);
  return status === AppStatusCode.Active;
}

// commandsHint says why the Commands tab can't be used ("" when it can):
// the agent too old to run commands wins over a stopped app.
export function commandsHint({ hasExec, running }: { hasExec: boolean; running: boolean }): string {
  if (!hasExec) return "Update the server's agent to run commands";
  if (!running) return "Start the app to run commands";
  return "";
}

// paramErrors are a declared command's values' problems by parameter, as
// the agent checks them (xwinterflow Resolve): an empty value is no
// value and takes the default; a required one needs either; a value must
// match the pattern (checked as well as JavaScript can: see
// matchesPattern); a value standing for a whole argument can't start
// with "-".
export function paramErrors(cmd: DeclaredCommand, values: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const p of cmd.params ?? []) {
    const v = values[p.name] || p.default || "";
    if (p.required && v === "") out[p.name] = "Enter a value: it is required.";
    else if (v !== "" && !matchesPattern(p.pattern, v)) out[p.name] = `Must match ${p.pattern}`;
    else if (v.startsWith("-") && (cmd.argv ?? []).includes(`{${p.name}}`)) out[p.name] = "Can't start with -";
  }
  return out;
}

// missingRequired reports a required parameter with neither a value nor
// a default (Run stays disabled until each has one).
export function missingRequired(cmd: DeclaredCommand, values: Record<string, string>): boolean {
  return (cmd.params ?? []).some((p) => p.required && !(values[p.name] || p.default));
}

// PARAM_RE is a {param} in a declared command (xwinterflow placeholderRE).
const PARAM_RE = /\{([a-z][a-z0-9_]{0,63})\}/g;

// secretArgs are the secret parameters a declared command puts in its
// command line, where the server's process list shows them.
export function secretArgs(cmd: DeclaredCommand): string[] {
  const secret = new Set((cmd.params ?? []).filter((p) => p.secret).map((p) => p.name));
  const out: string[] = [];
  for (const a of cmd.argv ?? []) {
    for (const m of a.matchAll(PARAM_RE)) if (secret.has(m[1]) && !out.includes(m[1])) out.push(m[1]);
  }
  return out;
}

// runTitle names a run: its declared command, else its argv.
export function runTitle(run: Pick<Run, "command" | "argv" | "argv_truncated">, commands?: DeclaredCommand[] | null): string {
  if (run.command) {
    const cmd = commands?.find((c) => c.name === run.command);
    return cmd?.label || run.command;
  }
  const line = (run.argv ?? []).map(quoteArg).join(" ");
  return run.argv_truncated ? `${line} …` : line;
}

// quoteArg shows one argument as it would be typed: quoted when it holds
// whitespace or quotes, or is empty.
export function quoteArg(a: string): string {
  if (a !== "" && !/[\s'"\\]/.test(a)) return a;
  return `"${a.replace(/(["\\])/g, "\\$1")}"`;
}

const ENDED: Record<Exclude<RunStatus, "starting" | "running" | "exited">, string> = {
  timed_out: "Timed out",
  stopped: "Stopped",
  lost: "Lost",
};

// runStatusText is a run's state in a few words: "Running 0:42",
// "Exit 0 · 12 s", "Timed out · 5 min".
export function runStatusText(run: Run, now: number): string {
  const start = Date.parse(run.started_at);
  const end = run.ended_at ? Date.parse(run.ended_at) : now;
  const secs = Number.isFinite(start) ? Math.max(0, (end - start) / 1000) : 0;
  if (run.status === "starting") return "Starting";
  if (run.status === "running") return `Running ${clock(secs)}`;
  const took = formatDuration(secs);
  if (run.status === "exited") return `Exit ${run.exit_code ?? "?"} · ${took}`;
  return `${ENDED[run.status] ?? run.status} · ${took}`;
}

function clock(secs: number): string {
  const s = Math.floor(secs);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const pad = (n: number) => String(n).padStart(2, "0");
  return h ? `${h}:${pad(m)}:${pad(s % 60)}` : `${m}:${pad(s % 60)}`;
}

// serviceNames are the compose services of an app's running containers
// and those its declared commands name, sorted. A container's service is
// the one the agent reports (its compose label, whatever container_name
// says); from an older agent that reports none it is read from the name
// (the project prefix wf-<appId>- and the replica suffix dropped, as
// serviceLabels does). `docker compose run` containers are never a run's
// target, so they are left out.
export function serviceNames(
  appId: string,
  containers: Pick<ContainerStatusWire, "name" | "service" | "one_off" | "status_code">[],
  commands?: DeclaredCommand[] | null,
): string[] {
  const prefix = `wf-${appId}-`;
  const names = new Set<string>();
  for (const c of containers) {
    if (c.status_code !== AppStatusCode.Active || c.one_off) continue;
    if (c.service) {
      names.add(c.service);
      continue;
    }
    const base = c.name.startsWith(prefix) ? c.name.slice(prefix.length) : c.name;
    names.add(base.replace(/-\d+$/, ""));
  }
  for (const c of commands ?? []) names.add(c.service);
  return [...names].filter(Boolean).sort();
}

// runTone is a run's colour: live and a clean exit read ok, a failed exit
// or a lost run bad, a timeout warn, a stop idle.
export function runTone(run: Pick<Run, "status" | "exit_code">): StatusTone {
  switch (run.status) {
    case "starting":
    case "running":
      return "ok";
    case "exited":
      return run.exit_code === 0 ? "ok" : "bad";
    case "timed_out":
      return "warn";
    case "stopped":
      return "idle";
    default:
      return "bad";
  }
}
