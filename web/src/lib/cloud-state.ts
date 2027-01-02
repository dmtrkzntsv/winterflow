import { useSyncExternalStore } from "react";

import { apiBase } from "@/config";
import { ApiError, createJsonClient } from "@/lib/api";

// CloudState is how a connected server stands with Winterflow cloud:
// refused: the cloud turned it away and nothing is tried until a restart;
// off: the server's own identity can't be used. reason is text for people.
// alert_rules_sent: the cloud sent the server's alert rules, if only an empty list.
export type CloudState = {
  state: "connected" | "connecting" | "refused" | "off";
  since: string;
  reason: string;
  alert_rules_sent?: boolean;
};

let current: CloudState | null = null;
const listeners = new Set<() => void>();

function set(next: CloudState | null) {
  current = next;
  listeners.forEach((l) => l());
}

export function useCloudState(): CloudState | null {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => {
        listeners.delete(l);
      };
    },
    () => current,
  );
}

export const resetCloudState = () => set(null);

// A read that hangs must not stop the later ones.
const TIMEOUT_MS = 10_000;

// readCloudState asks the server and keeps the answer for the layout. It
// needs a session, so it also tells whether there is one: "out" is the 401
// alone, and "unknown" anything else that failed (a busy server answers 503).
export async function readCloudState(): Promise<"in" | "out" | "unknown"> {
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), TIMEOUT_MS);
  try {
    set(await createJsonClient(apiBase).call<CloudState>("/api/v1/console/get-cloud-state", { signal: ctl.signal }));
    return "in";
  } catch (e) {
    return e instanceof ApiError && e.status === 401 ? "out" : "unknown";
  } finally {
    clearTimeout(timer);
  }
}
