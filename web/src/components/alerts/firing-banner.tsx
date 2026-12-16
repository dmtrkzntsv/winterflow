import { Link } from "react-router-dom";
import { ArrowRight, TriangleAlert } from "lucide-react";

import { StatusDot } from "@/components/status";
import { useActiveAlerts } from "@/hooks/use-alerts";
import { useNow } from "@/hooks/use-now";
import { activeKey, entryPath, isProblem, isWarning, sinceText } from "@/lib/alerts";
import { activeTitle, firingSummary } from "@/lib/alert-text";
import { INBOX_PATH } from "@/lib/routes";

// FiringBanner is the top banner of a server's Monitoring page (or an
// app's page): what is firing there now, in plain words, with how long.
// On a server it also lists its apps' alerts and links each one to the app.
// It lists at most MAX_LINES alerts, then "and N more" leading to the
// Inbox, so a storm of alerts cannot push the charts off the screen. It
// shows nothing while all is quiet. A screen reader hears only the count of
// firing alerts, when it changes (a polite status line); the ticking
// "for N min" is not announced. A server's settings errors are listed too,
// each leading to the page that fixes it; its warnings are only in the
// Inbox.
const MAX_LINES = 5;

export function FiringBanner({ serverId, appId }: { serverId: string; appId?: string }) {
  const { data } = useActiveAlerts(serverId, appId || null);
  const now = useNow();
  const firing = (appId ? data.filter((a) => a.app_id === appId) : data).filter((a) => !isWarning(a));
  const count = firing.length;
  const shown = firing.slice(0, MAX_LINES);
  const more = count - shown.length;
  return (
    <>
      {/* Always mounted, so a change of its text is announced. */}
      <p role="status" className="sr-only">
        {count > 0 ? firingSummary(firing) : ""}
      </p>
      {count > 0 ? (
        <div
          role="region"
          aria-label="Firing alerts"
          className="rounded-xl border border-status-bad/30 bg-status-bad/5 px-4 py-3"
        >
          <div className="flex items-center justify-between gap-3">
            <h2 className="flex items-center gap-2 text-sm font-semibold text-foreground">
              <TriangleAlert className="size-4 text-status-bad" aria-hidden />
              {firingSummary(firing)}
            </h2>
            <Link
              to={INBOX_PATH}
              className="inline-flex min-h-8 items-center gap-1 text-xs max-sm:min-h-10 text-muted-foreground transition-colors duration-150 hover:text-foreground"
            >
              Inbox
              <ArrowRight className="size-3.5" aria-hidden />
            </Link>
          </div>
          <ul className="mt-1 grid gap-1 text-sm">
            {shown.map((a) => {
              const title = activeTitle(a);
              // An app's alert on its server's page leads to the app, a
              // problem to its settings page; an alert about the page itself
              // needs no link.
              const problem = isProblem(a);
              const linked = problem || (Boolean(a.app_id) && !appId);
              // A problem's message is all it says: it wraps instead of
              // being cut.
              const text = problem ? "min-w-0 break-words font-medium [overflow-wrap:anywhere]" : "truncate font-medium";
              return (
                <li key={activeKey(a)} className="flex min-w-0 items-start gap-2">
                  <StatusDot tone="bad" className="mt-[7px]" />
                  {linked ? (
                    <Link to={entryPath(a)} className={`${text} hover:underline`}>
                      {title}
                    </Link>
                  ) : (
                    <span className={text}>{title}</span>
                  )}
                  <span className="ml-auto shrink-0 pt-0.5 text-xs text-muted-foreground tabular-nums">
                    for {sinceText(a.since, now)}
                  </span>
                </li>
              );
            })}
          </ul>
          {more > 0 ? (
            <Link
              to={INBOX_PATH}
              className="mt-1 inline-flex min-h-8 items-center text-xs text-muted-foreground transition-colors duration-150 hover:text-foreground hover:underline max-sm:min-h-10"
            >
              and {more} more
            </Link>
          ) : null}
        </div>
      ) : null}
    </>
  );
}
