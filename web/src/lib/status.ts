import { AppStatusCode } from "@/context/apps-context-base";
import type { ServerLiveness } from "@/context/servers-context-base";
import { STATE_LABELS, type BackupState } from "@/lib/backups";

// StatusTone is the colour family of a state: one token each in index.css
// (--status-ok|warn|bad|idle), so the same state looks the same on every
// page.
export type StatusTone = "ok" | "warn" | "bad" | "idle";

// StatusInfo is a state as the UI shows it: the tone, the word, and whether
// it is a moving state (pulses).
export type StatusInfo = { tone: StatusTone; label: string; pulse?: boolean };

export const TONE_DOT_CLASS: Record<StatusTone, string> = {
  ok: "bg-status-ok",
  warn: "bg-status-warn",
  bad: "bg-status-bad",
  idle: "bg-status-idle",
};

export const TONE_PILL_CLASS: Record<StatusTone, string> = {
  ok: "bg-status-ok/15 text-foreground",
  warn: "bg-status-warn/15 text-foreground",
  bad: "bg-status-bad/15 text-foreground",
  idle: "bg-muted text-muted-foreground",
};

const APP: Record<number, StatusInfo> = {
  [AppStatusCode.Active]: { tone: "ok", label: "Running" },
  [AppStatusCode.Idle]: { tone: "warn", label: "Idle" },
  [AppStatusCode.Restarting]: { tone: "warn", label: "Restarting", pulse: true },
  [AppStatusCode.Problematic]: { tone: "bad", label: "Problematic" },
  [AppStatusCode.Stopped]: { tone: "idle", label: "Stopped" },
  [AppStatusCode.Unknown]: { tone: "idle", label: "Unknown" },
};

// NO_REPORT is an app no status report has covered yet; NO_CONTAINERS one
// the agent reported Unknown for, which at the app level means it has no
// containers (a deploy that never started any, or one taken down).
const NO_REPORT: StatusInfo = { tone: "idle", label: "No status yet" };
const NO_CONTAINERS: StatusInfo = { tone: "idle", label: "No containers" };

// FAILED is an app whose deploy failed (its create's error), until a later
// report shows it running.
export const FAILED: StatusInfo = { tone: "bad", label: "Failed" };

// appStatus maps an app's status code (the aggregate of its containers) to
// its tone and word; failed (a failed deploy the apps context holds) reads
// Failed. A missing code reads No status yet, never "down": the UI doesn't
// infer that from missing data. A code the UI doesn't know reads Unknown.
export function appStatus(code: number | undefined, failed = false): StatusInfo {
  if (failed) return FAILED;
  if (code === undefined) return NO_REPORT;
  if (code === AppStatusCode.Unknown) return NO_CONTAINERS;
  return APP[code] ?? APP[AppStatusCode.Unknown];
}

// containerStatus maps one container's status code: Unknown is a state the
// agent couldn't place (removing, …), not a missing container.
export function containerStatus(code: number | undefined): StatusInfo {
  return APP[code ?? AppStatusCode.Unknown] ?? APP[AppStatusCode.Unknown];
}

// serverStatus says whether a server's agent is connected: a server that was
// disconnected on purpose reads so and never Offline, then live liveness,
// then whether it ever reported in. A standalone install's server
// is the process itself.
export function serverStatus({
  liveness,
  lastSeenAt,
  disconnectedAt,
  standalone,
}: {
  liveness?: ServerLiveness;
  lastSeenAt: string | null;
  disconnectedAt?: string | null;
  standalone: boolean;
}): StatusInfo {
  if (standalone) return { tone: "ok", label: "This server" };
  if (disconnectedAt) return { tone: "idle", label: "Disconnected" };
  if (liveness === "online") return { tone: "ok", label: "Online" };
  if (!lastSeenAt) return { tone: "idle", label: "Never connected" };
  return { tone: "bad", label: "Offline" };
}

const BACKUP_TONE: Record<BackupState, Omit<StatusInfo, "label">> = {
  ok: { tone: "ok" },
  running: { tone: "ok", pulse: true },
  never: { tone: "idle" },
  off: { tone: "idle" },
  late: { tone: "warn" },
  failing: { tone: "bad" },
};

// backupStatus maps a backup's health state to its tone and word.
export function backupStatus(state: BackupState): StatusInfo {
  return { ...BACKUP_TONE[state], label: STATE_LABELS[state] };
}

// RESTORING is a backup's state while it is being restored (the app is
// stopped meanwhile).
export const RESTORING: StatusInfo = { tone: "warn", label: "Restoring", pulse: true };
