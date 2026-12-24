import { useEffect, useState } from "react";

import { checkHostname } from "@/lib/cloudflare";

const DEBOUNCE_MS = 400;

// useTunnelCheck asks, while enabled, whether an app could publish hostname
// through Cloudflare, and answers why not ("" when it could, or when that
// isn't known: a failed check is advisory).
export function useTunnelCheck(serverId: string, appId: string | undefined, hostname: string, enabled: boolean): string {
  const [result, setResult] = useState({ hostname: "", reason: "" });
  useEffect(() => {
    if (!enabled) return;
    const ctl = new AbortController();
    const timer = setTimeout(() => {
      checkHostname(serverId, hostname, appId, ctl.signal).then(
        (a) => {
          if (!ctl.signal.aborted) setResult({ hostname, reason: a.usable ? "" : a.reason });
        },
        () => {},
      );
    }, DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      ctl.abort();
    };
  }, [serverId, appId, hostname, enabled]);
  return enabled && result.hostname === hostname ? result.reason : "";
}
