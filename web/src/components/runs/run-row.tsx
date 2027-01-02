import type { ReactNode } from "react";

import { ErrorText } from "@/components/error-text";
import { Row } from "@/components/section";
import { StatusDot } from "@/components/status";
import { Button } from "@/components/ui/button";
import { isLive, runStatusText, runTone, runWho, stopErrorPrefix, type Run } from "@/lib/app-commands";
import { relativeTime } from "@/lib/utils";

// OFFLINE_LIVE: a run the history holds as live, on a server that is not
// connected: it was running when the server went offline.
export const OFFLINE_LIVE = "Running when the server went offline";

// DISCONNECTED_LIVE is the same on a server that was disconnected from
// Winterflow: nobody will tell how the run ended.
export const DISCONNECTED_LIVE = "Running when the server was disconnected";

// RunRow is one run in a RowList: its command, outcome and running time,
// who started it and when; Stop while live on a connected server, and
// View. place names where it ran (a page of several apps); testId
// defaults to run-<run id> (a page of several servers needs its own).
export function RunRow({
  run,
  title,
  now,
  offline,
  disconnected,
  place,
  canStop,
  stopping,
  stopError,
  viewing,
  onStop,
  onView,
  testId,
}: {
  run: Run;
  title: string;
  now: number;
  offline?: boolean;
  // disconnected: the server is offline for good.
  disconnected?: boolean;
  place?: ReactNode;
  canStop?: boolean;
  stopping?: boolean;
  stopError?: string;
  viewing?: boolean;
  onStop?: () => void;
  onView: () => void;
  testId?: string;
}) {
  const live = isLive(run);
  const status = live && offline ? (disconnected ? DISCONNECTED_LIVE : OFFLINE_LIVE) : runStatusText(run, now);
  return (
    <Row
      testId={testId ?? `run-${run.run_id}`}
      leading={<StatusDot tone={live && offline ? "idle" : runTone(run)} pulse={live && !offline} />}
      title={<span className="font-mono">{title}</span>}
      description={
        // On a phone the line wraps: the place and who would cut the status.
        <span className="max-sm:whitespace-normal max-sm:[overflow-wrap:anywhere]">
          {place ? <>{place} · </> : null}
          {[status, runWho(run)].filter(Boolean).join(" · ")}
        </span>
      }
      // A stop's note is stale beside a run that reads ended.
      detail={live && stopError ? <ErrorText text={stopError} prefix={stopErrorPrefix(stopError)} /> : undefined}
      meta={run.started_at ? relativeTime(new Date(run.started_at), now) : undefined}
      actions={
        <>
          {live && canStop && !offline && onStop ? (
            <Button variant="outline" size="sm" disabled={!!stopping} aria-label={`${stopping ? "Stopping" : "Stop"} ${title}`} onClick={onStop}>
              {stopping ? "Stopping…" : "Stop"}
            </Button>
          ) : null}
          <Button variant="ghost" size="sm" aria-label={`View ${title}`} onClick={onView} disabled={!!viewing}>
            View
          </Button>
        </>
      }
    />
  );
}
