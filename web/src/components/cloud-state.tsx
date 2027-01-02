import { useEffect } from "react";
import { CloudOff } from "lucide-react";

import { useAuth } from "@/context/use-auth";
import { useNotifications } from "@/context/use-notifications";
import { useCloudState } from "@/lib/cloud-state";
import { useInstance } from "@/lib/instance";
import { relativeTime } from "@/lib/utils";

const REREAD_MS = 30_000;

// CloudStateLine says, on every page of a connected server, when the server
// has no connection to Winterflow cloud and, if it gave one, the reason.
export function CloudStateLine() {
  const { connected } = useInstance();
  return connected ? <Line /> : null;
}

function Line() {
  const { recheck } = useAuth();
  const { connected: streaming } = useNotifications();
  const cloud = useCloudState();
  const known = cloud !== null;

  // Nothing tells the browser about a change, so it asks: when it has no
  // answer yet, when the event stream opens (the server may have restarted),
  // when the page becomes visible, and now and then while it is.
  useEffect(() => {
    if (!known || streaming) void recheck?.();
  }, [known, streaming, recheck]);
  useEffect(() => {
    const ask = () => {
      if (document.visibilityState === "visible") void recheck?.();
    };
    const timer = setInterval(ask, REREAD_MS);
    document.addEventListener("visibilitychange", ask);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", ask);
    };
  }, [recheck]);

  const down = cloud !== null && cloud.state !== "connected";
  const since = down ? new Date(cloud.since) : null;
  return (
    // Always mounted, so a screen reader hears the change.
    <div role="status">
      {down ? (
        <div
          data-testid="cloud-state"
          className="flex items-start gap-3 rounded-xl border border-status-warn/40 bg-status-warn/10 px-4 py-3 text-sm"
        >
          <CloudOff className="mt-0.5 size-4 shrink-0 text-status-warn" aria-hidden />
          <div className="min-w-0 space-y-0.5">
            <p className="font-medium">
              Not connected to Winterflow cloud.
              {since && !Number.isNaN(since.getTime()) ? (
                <span className="font-normal text-muted-foreground"> Since {relativeTime(since)}.</span>
              ) : null}
            </p>
            <p className="break-words text-muted-foreground">
              {cloud.reason ||
                `${cloud.state === "connecting" ? "The server keeps trying. " : ""}Your apps run as before, and you can manage them here.`}
            </p>
          </div>
        </div>
      ) : null}
    </div>
  );
}
