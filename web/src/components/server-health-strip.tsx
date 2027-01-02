import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { ChevronRight } from "lucide-react";

import { NowList } from "@/components/now-strip";
import { StatusDot } from "@/components/status";
import type { Server } from "@/context/servers-context-base";
import { useServers } from "@/context/use-servers";
import { useMetricsOverview } from "@/hooks/use-metrics";
import { useNow } from "@/hooks/use-now";
import { useInstance } from "@/lib/instance";
import { lastSeenText, liveFigures, nowItems } from "@/lib/kpi";
import { monitoringPath } from "@/lib/routes";
import { serverStatus } from "@/lib/status";
import { relativeTime } from "@/lib/utils";

// ServerHealthStrip is the Apps page's one line about this server: the same
// live figures as Monitoring's line (CPU, memory, the fullest disk, load,
// temperature, network, disk I/O) — or why there are none (offline, disconnected, never
// connected, no data yet) — and the way to Monitoring. The server's
// IP, cores and agent version live in Settings → Server → General. The whole
// strip opens Monitoring (on a phone it ends in a "›", the word hidden, so
// it stays one line).
export function ServerHealthStrip({ server }: { server: Server }) {
  const { statusByServer } = useServers();
  const { oneServer } = useInstance();
  const { data } = useMetricsOverview();
  const entry = data?.servers?.find((s) => s.server_id === server.id);
  // Liveness is known once the servers context has it (or the overview does,
  // should the context's seed have failed); until then nothing is claimed.
  const liveness = oneServer ? "online" : (statusByServer[server.id] ?? entry?.liveness);
  // The same mapping as the server switcher and Settings → General.
  const status = serverStatus({ liveness, lastSeenAt: server.lastSeenAt, disconnectedAt: server.disconnectedAt, standalone: oneServer });
  // The clock ticks only while an offline server's age is on screen.
  const now = useNow(60_000, status.tone === "bad");
  const latest = entry?.latest?.server;

  let body: ReactNode;
  if (server.disconnectedAt && !oneServer) {
    body = (
      <span className="inline-flex items-center gap-2">
        <StatusDot tone={status.tone} />
        <span className="font-medium">{status.label}</span>
        <span className="text-muted-foreground">· {relativeTime(new Date(server.disconnectedAt))}</span>
      </span>
    );
  } else if (liveness === undefined) {
    body = <span className="text-muted-foreground">Checking this server…</span>;
  } else if (status.tone === "bad") {
    body = (
      <span className="inline-flex items-center gap-2">
        <StatusDot tone={status.tone} />
        <span className="font-medium">{status.label}</span>
        <span className="text-muted-foreground">· {lastSeenText(server.lastSeenAt, now)}</span>
      </span>
    );
  } else if (status.tone === "idle") {
    body = (
      <span className="inline-flex items-center gap-2 text-muted-foreground">
        <StatusDot tone="idle" />
        Waiting for this server to connect for the first time
      </span>
    );
  } else if (!latest) {
    body = <span className="text-muted-foreground">No data yet</span>;
  } else {
    body = <NowList items={nowItems(liveFigures(latest))} />;
  }

  return (
    <div
      role="region"
      aria-label="Server health"
      className="relative flex min-h-10 items-center gap-3 rounded-xl border bg-card px-4 py-2 text-sm transition-colors duration-150 hover:border-primary/40"
    >
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1">{body}</div>
      <Link
        to={monitoringPath(server.id)}
        aria-label="Monitoring"
        className="inline-flex min-h-8 shrink-0 items-center gap-1 font-medium text-muted-foreground transition-colors duration-150 after:absolute after:inset-0 after:rounded-xl hover:text-foreground focus-visible:outline-none focus-visible:after:ring-2 focus-visible:after:ring-ring max-sm:min-h-10"
      >
        <span className="max-sm:hidden">Monitoring</span>
        <ChevronRight className="size-4" aria-hidden />
      </Link>
    </div>
  );
}
