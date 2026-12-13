import { HardDrive, LayoutGrid } from "lucide-react";
import { Link } from "react-router-dom";

import { ChartEmpty } from "@/components/chart-parts";
import { Card } from "@/components/ui/card";
import { DISK_BAD, DISK_WARN, appLabel } from "@/lib/kpi";
import { formatPercent, formatSize, lastPoint, type AppSeries, type Disk } from "@/lib/metrics";
import { appPath } from "@/lib/routes";
import { TONE_DOT_CLASS } from "@/lib/status";
import { cn } from "@/lib/utils";


// fillClass colours a usage bar: calm until it gets full.
function fillClass(pct: number): string {
  if (pct >= DISK_BAD) return TONE_DOT_CLASS.bad;
  if (pct >= DISK_WARN) return TONE_DOT_CLASS.warn;
  return "bg-primary/70";
}

export type NowItem = {
  label: string;
  value: string;
  // detail is a muted note after the value ("2.1 GB of 8 GB", "/srv").
  detail?: string;
  // warn/bad put a coloured dot before the label: worth a look, a problem.
  tone?: "warn" | "bad";
};

// NowStrip is the page's one line of live figures, everything at a glance;
// the widgets under it carry the trends. On a narrow screen it wraps.
export function NowStrip({ items }: { items: NowItem[] }) {
  return (
    <dl
      data-testid="now-strip"
      className="flex flex-wrap items-baseline gap-x-6 gap-y-2 rounded-lg border bg-card px-4 py-2.5 text-sm"
    >
      {items.map((it) => (
        <div key={it.label} className="flex min-w-0 items-baseline gap-1.5">
          <dt className="flex items-center gap-1.5 self-center text-xs text-muted-foreground">
            {it.tone ? (
              <span aria-hidden className={cn("size-1.5 rounded-full", TONE_DOT_CLASS[it.tone])} />
            ) : null}
            {it.label}
            {it.tone ? <span className="sr-only">{it.tone === "bad" ? "(critical)" : "(high)"}</span> : null}
          </dt>
          <dd className="font-semibold tabular-nums">
            {it.value}
            {it.detail ? (
              <span className="ml-1.5 text-xs font-normal text-muted-foreground">{it.detail}</span>
            ) : null}
          </dd>
        </div>
      ))}
    </dl>
  );
}

function Bar({ pct, className, label }: { pct: number; className: string; label: string }) {
  return (
    <div
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(pct)}
      className="h-1.5 overflow-hidden rounded-full bg-muted"
    >
      <div className={cn("h-full rounded-full", className)} style={{ width: `${Math.min(100, Math.max(0, pct))}%` }} />
    </div>
  );
}

function CardTitle({ children, aside }: { children: string; aside?: string }) {
  return (
    <div className="flex min-h-5 items-center gap-2">
      <h3 className="truncate text-sm font-medium text-muted-foreground">{children}</h3>
      {aside ? <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">{aside}</span> : null}
    </div>
  );
}

// DisksCard is each filesystem the agent watches, fullest first: where it
// is mounted, a usage bar that turns amber past 80% and red past 90%, and
// how much of it is used. The latest sample's, whatever the range.
export function DisksCard({ disks }: { disks: Disk[] | null | undefined }) {
  const list = (disks ?? [])
    .filter((d) => d.total > 0)
    .map((d) => ({ ...d, pct: (100 * d.used) / d.total }))
    .sort((a, b) => b.pct - a.pct);
  return (
    <Card data-slot="widget-card" data-testid="disks-card" className="flex min-w-0 flex-col gap-3 p-3.5">
      <CardTitle>Disks</CardTitle>
      {list.length === 0 ? (
        <ChartEmpty icon={HardDrive} className="py-6" message="No disk figures yet." />
      ) : (
        <ul className="space-y-3.5">
          {list.map((d) => (
            <li key={d.mount} className="space-y-1.5">
              {/* On a narrow card the mount path takes its own line. */}
              <div className="flex flex-wrap items-baseline gap-x-2 text-sm">
                <span className="min-w-0 break-all font-mono text-[13px] max-sm:basis-full" title={d.mount}>
                  {d.mount}
                </span>
                <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">
                  {formatSize(d.used)} of {formatSize(d.total)}
                </span>
                <span className="w-10 shrink-0 text-right font-medium tabular-nums">{formatPercent(d.pct)}</span>
              </div>
              <Bar pct={d.pct} className={fillClass(d.pct)} label={`${d.mount} used`} />
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}

// known is false for an app deleted within the range: listed, not linked.
type AppNow = { id: string; name: string; known: boolean; cpu?: number; mem?: number };

// cpuText is an app's CPU share: an idle app reads "<0.1%", not "0.0%".
function cpuText(v: number | undefined): string {
  if (v !== undefined && v > 0 && v < 0.1) return "<0.1%";
  return formatPercent(v);
}

// AppsNowCard is what each app uses (its newest sample in the range), the
// hungriest by memory first: CPU as a figure (its share of the machine),
// memory as a figure over a bar against the hungriest app, so the one to
// look at stands out. Each name opens the app.
export function AppsNowCard({
  serverId,
  series,
  names,
}: {
  serverId: string;
  series: AppSeries[];
  names: Map<string, string>;
}) {
  const rows: AppNow[] = series
    .map((a) => {
      const p = lastPoint(a.points);
      const name = names.get(a.app_id);
      return { id: a.app_id, name: name !== undefined ? appLabel(name) : "Removed app", known: name !== undefined, cpu: p?.cpu, mem: p?.mem_used };
    })
    .sort((a, b) => (b.mem ?? -1) - (a.mem ?? -1));
  const maxMem = Math.max(0, ...rows.map((r) => r.mem ?? 0));
  return (
    <Card data-slot="widget-card" data-testid="apps-now" className="flex min-w-0 flex-col gap-2 p-3.5">
      <CardTitle aside={rows.length ? "Latest in range" : undefined}>What each app uses</CardTitle>
      {rows.length === 0 ? (
        <ChartEmpty icon={LayoutGrid} className="py-6" message="No app samples yet." />
      ) : (
        <table className="w-full table-fixed text-sm">
          <thead>
            <tr className="text-left text-xs text-muted-foreground">
              <th className="w-[40%] pb-1.5 font-normal">App</th>
              <th className="w-[18%] pb-1.5 pr-3 text-right font-normal">CPU</th>
              <th className="pb-1.5 font-normal">
                Memory <span className="max-sm:hidden">(bar: against the largest app)</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.id} className="border-t border-border/60">
                <td className="py-2 pr-3">
                  {r.known ? (
                    <Link
                      to={appPath(serverId, r.id)}
                      className="block truncate rounded-sm font-medium hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                    >
                      {r.name}
                    </Link>
                  ) : (
                    <span className="block truncate text-muted-foreground">{r.name}</span>
                  )}
                </td>
                <td className="py-2 pr-3 text-right tabular-nums">{cpuText(r.cpu)}</td>
                <td className="py-2">
                  <div className="flex items-center gap-3">
                    <span className="w-16 shrink-0 tabular-nums">{formatSize(r.mem)}</span>
                    {/* Decorative: the figure says it. */}
                    <div aria-hidden className="h-1.5 flex-1 overflow-hidden rounded-full bg-muted">
                      <div
                        className="h-full rounded-full bg-primary/60"
                        style={{ width: `${maxMem > 0 ? (100 * (r.mem ?? 0)) / maxMem : 0}%` }}
                      />
                    </div>
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Card>
  );
}
