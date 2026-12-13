// Deploy failures are known to the browser only (a create's error arrives
// over SSE and the API keeps no per-app record of it), so a marker is kept
// in localStorage: a reload, or a second tab, still shows the app as Failed
// until a status report shows it running. Only the time is stored, never
// the error: compose output can carry an interpolated secret, and storage
// outlives sign-out. The error text stays in the tab that saw it; elsewhere
// the failure reads as FAILED_ELSEWHERE.
//
// Each app has its own key, so two tabs writing at once never drop each
// other's entries. A marker is forgotten after FAILURE_TTL_MS: the app may
// have been fixed from another browser or the API, and a report other than
// Running (a stop, say) would never clear it.

export const DEPLOY_FAILURE_PREFIX = "winterflow.deployFailed.";
export const FAILURE_TTL_MS = 24 * 60 * 60 * 1000;
export const FAILED_ELSEWHERE = "The last deploy failed. Open the app's logs for the details.";
// Earlier builds kept every app's failure, error text included, under one
// key; it is removed on the first read.
const LEGACY_KEY = "winterflow.deployFailures";

// Failure is one app's remembered failure: when it was noted.
export type Failure = { at: number };

// loadDeployFailures reads the remembered failures (app id → when),
// leaving out, and removing, those older than FAILURE_TTL_MS.
export function loadDeployFailures(now = Date.now()): Record<string, Failure> {
  const out: Record<string, Failure> = {};
  try {
    localStorage.removeItem(LEGACY_KEY);
    const expired: string[] = [];
    for (let i = 0; i < localStorage.length; i++) {
      const key = localStorage.key(i);
      if (!key?.startsWith(DEPLOY_FAILURE_PREFIX)) continue;
      const at = Number(localStorage.getItem(key));
      if (!Number.isFinite(at) || now - at > FAILURE_TTL_MS) expired.push(key);
      else out[key.slice(DEPLOY_FAILURE_PREFIX.length)] = { at };
    }
    for (const key of expired) localStorage.removeItem(key);
  } catch {
    // Storage unavailable: nothing remembered.
  }
  return out;
}

// rememberDeployFailure stores one app's failure (its time only).
export function rememberDeployFailure(appId: string, now = Date.now()): void {
  try {
    localStorage.setItem(DEPLOY_FAILURE_PREFIX + appId, String(now));
  } catch {
    // Storage full or unavailable: the failure still shows in this tab.
  }
}

// forgetDeployFailures drops the given apps' failures and nothing else.
export function forgetDeployFailures(appIds: readonly string[]): void {
  try {
    for (const id of appIds) localStorage.removeItem(DEPLOY_FAILURE_PREFIX + id);
  } catch {
    // Storage unavailable: nothing to forget.
  }
}

// isExpired says whether a failure noted at `at` is past FAILURE_TTL_MS.
export function isExpired(failure: Failure, now = Date.now()): boolean {
  return now - failure.at > FAILURE_TTL_MS;
}
