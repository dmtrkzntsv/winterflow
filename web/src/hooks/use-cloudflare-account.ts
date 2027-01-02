import { useCallback, useEffect, useRef, useState } from "react";

import { useNotifications } from "@/context/use-notifications";
import { CLOUDFLARE_NOTIFICATION, getConnection, type CloudflareConnection, type CloudflareConnectionRead } from "@/lib/cloudflare";
import { useInstance } from "@/lib/instance";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";

// useCloudflareAccount is the organization's Cloudflare account for a form
// that offers its domains. Unlike useCloudflareConnection it has no timer:
// it reads when the form opens, when the account changed, and when the user
// comes back to the tab (from connecting one in another). A connected
// server's local UI has no account to read: the cloud holds it.
export function useCloudflareAccount(): CloudflareConnectionRead {
  const { subscribe } = useNotifications();
  const { connected } = useInstance();
  const [connection, setConnection] = useState<CloudflareConnection | null>(null);
  const [error, setError] = useState("");
  const reloadRef = useRef<(() => Promise<void>) | null>(null);

  useEffect(() => {
    if (connected) return;
    let alive = true;
    const reload = oneAtATime(async () => {
      if (!alive) return;
      try {
        const answer = await withDeadline(READ_DEADLINE_MS, (signal) => getConnection(signal));
        if (!alive) return;
        setConnection(answer);
        setError("");
      } catch (e) {
        if (alive) setError(e instanceof Error && e.message ? e.message : "The read failed");
      }
    });
    reloadRef.current = reload;
    void reload();
    const unsubscribe = subscribe((n) => {
      // A server's own events name it; the account's name none.
      if (n.type === CLOUDFLARE_NOTIFICATION && !(n.payload as { server_id?: string } | undefined)?.server_id) void reload();
    });
    const onVisible = () => {
      if (document.visibilityState === "visible") void reload();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      alive = false;
      reloadRef.current = null;
      unsubscribe();
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [subscribe, connected]);

  const reload = useCallback(() => reloadRef.current?.() ?? Promise.resolve(), []);
  return { connection, error, reload };
}
