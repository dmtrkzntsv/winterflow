// Deploy failures are known to the browser only (a create's error arrives
// over SSE and the API keeps no per-app record of it), so they are kept in
// localStorage: a reload, or a second tab, still shows the app as Failed
// with its error until a status report shows it running. A failure is
// forgotten after FAILURE_TTL_MS, so a stale one can't stick to an app
// forever.

export const DEPLOY_FAILURES_KEY = "winterflow.deployFailures";
export const FAILURE_TTL_MS = 7 * 24 * 60 * 60 * 1000;

type Stored = Record<string, { error: string; at: number }>;

function readStored(): Stored {
  try {
    const raw = localStorage.getItem(DEPLOY_FAILURES_KEY);
    if (!raw) return {};
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== "object" || parsed === null) return {};
    const out: Stored = {};
    for (const [id, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof v !== "object" || v === null) continue;
      const { error, at } = v as Record<string, unknown>;
      if (typeof error === "string" && typeof at === "number") out[id] = { error, at };
    }
    return out;
  } catch {
    return {};
  }
}

// loadDeployFailures reads the remembered failures (app id → error),
// leaving out those older than FAILURE_TTL_MS.
export function loadDeployFailures(now = Date.now()): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [id, v] of Object.entries(readStored())) {
    if (now - v.at <= FAILURE_TTL_MS) out[id] = v.error;
  }
  return out;
}

// saveDeployFailures remembers the current failures, keeping when each was
// first seen (a failure already stored keeps its time).
export function saveDeployFailures(failures: Record<string, string>, now = Date.now()): void {
  try {
    const before = readStored();
    const next: Stored = {};
    for (const [id, error] of Object.entries(failures)) {
      next[id] = { error, at: before[id]?.error === error ? before[id].at : now };
    }
    if (Object.keys(next).length === 0) localStorage.removeItem(DEPLOY_FAILURES_KEY);
    else localStorage.setItem(DEPLOY_FAILURES_KEY, JSON.stringify(next));
  } catch {
    // Storage full or unavailable: the failure still shows in this tab.
  }
}
