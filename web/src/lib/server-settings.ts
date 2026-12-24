// The server's agent settings (internal/domain/command/settings.go): the
// wire types, their bounds, and the two calls. get-settings is a plain read
// of the API's copy; update-settings answers 202 + request_id and the
// agent's answer arrives over SSE (waitFor).
import { apiBase } from "@/config";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { ApiError, apiFetch, createJsonClient, dispatchCommand, jsonPost, readApiError } from "@/lib/api";
import { serverSettingsPath, settingsPath } from "@/lib/routes";

export type ExecSettings = {
  timeout_seconds: number;
  output_bytes: number;
  per_app: number;
  per_server: number;
};

export type BackupSettings = { retention_days: number };
export type MonitoringSettings = { enabled: boolean; disk_interval_minutes: number };
export type PortSettings = { low: number; high: number };
export type IngressSettings = {
  enabled: boolean;
  acme_email: string;
  rate_limit_rps: number;
  rate_limit_burst: number;
  trusted_proxies: string[];
};

// ServerSettings holds the sections; one the agent never reported (an
// older agent) is absent, never zeros.
export type ServerSettings = {
  exec: ExecSettings;
  backups?: BackupSettings;
  monitoring?: MonitoringSettings;
  ports?: PortSettings;
  ingress?: IngressSettings;
};

export type ServerSection = "backups" | "monitoring" | "ports" | "ingress";

// SettingsChange is what a save replaces: whole sections.
export type SettingsChange = {
  exec?: ExecSettings;
  backups?: BackupSettings;
  monitoring?: MonitoringSettings;
  ports?: PortSettings;
  ingress?: IngressSettings;
};

// Problem is something wrong with the settings or what they run. section
// is a settings section or "file" (the file and env lines).
export type Problem = { id: string; section: string; key?: string; severity: "error" | "warning" | "info"; message: string };

export type IngressStatus = { running: boolean; http_port: number; https_port: number };
export type MonitoringStatus = { metrics: boolean; disk_scan: boolean };

export type ServerSettingsAnswer = {
  settings: ServerSettings;
  problems: Problem[];
  // bases: per section, a hash of its stored values, sent back by a save.
  bases: Record<string, string>;
  ingress: IngressStatus | null;
  monitoring: MonitoringStatus | null;
  // When the agent last reported them; null: never (the exec defaults).
  updated_at: string | null;
};

// SavedSettings is the agent's answer to a save: the whole file as saved.
export type SavedSettings = {
  settings: ServerSettings;
  warning?: string;
  problems?: Problem[];
  bases?: Record<string, string>;
  ingress?: IngressStatus;
  monitoring?: MonitoringStatus;
};

// The bounds of the exec settings (command.MaxExec*, MinExecOutputBytes).
export const EXEC_LIMITS = {
  timeout: { min: 1, max: 86400 },
  output: { min: 64 << 10, max: 64 << 20 },
  perApp: { min: 1, max: 50 },
  perServer: { min: 1, max: 50 },
} as const;

// The bounds of the server sections (command.Max*, MinDiskIntervalMinutes).
export const SERVER_LIMITS = {
  retentionDays: 36500,
  diskInterval: { min: 5, max: 525600 },
  port: { min: 1, max: 65535 },
  acmeEmailBytes: 254,
  rateLimitRps: 100000,
  rateLimitBurst: { min: 1, max: 1000000 },
  trustedProxies: 200,
} as const;

// MAX_SHOWN_PROBLEMS is how many problems of a section a page lists.
export const MAX_SHOWN_PROBLEMS = 50;

// SAVE_WAIT_MS bounds the wait for a save's answer: starting the proxy can
// take a moment (the API keeps the request for 10 minutes).
const SAVE_WAIT_MS = 120_000;

type WaitFor = Parameters<typeof dispatchCommand>[0];

const empty = (): ServerSettingsAnswer => ({
  settings: { exec: { timeout_seconds: 300, output_bytes: 1 << 20, per_app: 5, per_server: 50 } },
  problems: [],
  bases: {},
  ingress: null,
  monitoring: null,
  updated_at: null,
});

// normalize fills in what an answer may leave out.
function normalize(a: Partial<ServerSettingsAnswer> & { settings: ServerSettings }, at: string | null): ServerSettingsAnswer {
  return {
    settings: a.settings ?? empty().settings,
    problems: a.problems ?? [],
    bases: a.bases ?? {},
    ingress: a.ingress ?? null,
    monitoring: a.monitoring ?? null,
    updated_at: at,
  };
}

export async function getSettings(serverId: string, signal?: AbortSignal): Promise<ServerSettingsAnswer> {
  const out = await createJsonClient(apiBase).call<ServerSettingsAnswer>(
    `/api/v1/server/get-settings?server_id=${encodeURIComponent(serverId)}`,
    { signal },
  );
  return normalize(out, out.updated_at ?? null);
}

// savedAnswer reads a save's answer as get-settings would answer it.
export function savedAnswer(saved: SavedSettings): ServerSettingsAnswer {
  return normalize(saved, new Date().toISOString());
}

const SERVER_SECTIONS: ServerSection[] = ["backups", "monitoring", "ports", "ingress"];

// SettingsFailure is a save the agent answered with an error (or that a
// hub answered for it: see DELIVERY_FAILED).
export class SettingsFailure extends Error {}

// updateSettings saves whole sections; each server section goes with the
// base it was loaded with, so the agent refuses it when it changed
// meanwhile. exec needs no base (older agents know none). A refusal by the
// API is an ApiError with its status, the agent's a SettingsFailure: see
// answerLost.
export async function updateSettings(
  waitFor: WaitFor,
  serverId: string,
  change: SettingsChange,
  bases: Record<string, string>,
): Promise<SavedSettings> {
  const sent: Record<string, string> = {};
  for (const s of SERVER_SECTIONS) if (change[s] !== undefined) sent[s] = bases[s] ?? "";
  const body = { server_id: serverId, ...change, ...(Object.keys(sent).length ? { bases: sent } : {}) };
  const res = await apiFetch(`${apiBase}/api/v1/server/update-settings`, jsonPost(body));
  if (!res.ok) throw new ApiError((await readApiError(res)).message, res.status);
  const ref = ((await res.json()) as { data?: { request_id?: string } }).data?.request_id;
  if (!ref) throw new Error("No request id");
  const result = await waitFor(ref, SAVE_WAIT_MS);
  if (result.status && result.status !== 0) throw new SettingsFailure(result.error || "Couldn't save the settings");
  return result.payload as SavedSettings;
}

// DELIVERY_FAILED is the hub's failure for a command it could not hand to
// the agent (bus.ErrDeliveryFailed): the agent may have it all the same.
const DELIVERY_FAILED = "failed to deliver command to agent";

// answerLost: a save failed with e may have reached the agent all the
// same. Only the API's 4xx (it answers one before anything is sent) and
// the agent's own refusal are sure to have changed nothing; a 5xx, a
// broken connection, no answer in time or a hub that could not tell are
// not.
export function answerLost(e: unknown): boolean {
  if (e instanceof WaitTimeoutError) return true;
  if (e instanceof ApiError) return e.status >= 500;
  if (e instanceof SettingsFailure) return e.message === DELIVERY_FAILED;
  return true;
}

// problemPath is the settings page that fixes a problem of section: the
// Domains page for ingress, the organization's Cloudflare page for tunnel,
// the Agent page for the rest.
export function problemPath(serverId: string, section: string): string {
  if (section === "tunnel") return settingsPath("cloudflare");
  return serverSettingsPath(serverId, section === "ingress" ? "domains" : "agent");
}

const RANK: Record<Problem["severity"], number> = { error: 0, warning: 1, info: 2 };

// sectionProblems are the problems of section, errors before warnings
// before info, in the agent's order otherwise.
export function sectionProblems(problems: Problem[], section: string): Problem[] {
  return problems
    .map((p, i) => [p, i] as const)
    .filter(([p]) => p.section === section)
    .sort(([a, i], [b, j]) => RANK[a.severity] - RANK[b.severity] || i - j)
    .map(([p]) => p);
}

// shortensRetention: going from current to next days deletes copies
// sooner (0 keeps them all, so going to 0 never shortens).
export function shortensRetention(current: number, next: number): boolean {
  return next > 0 && (current === 0 || next < current);
}
