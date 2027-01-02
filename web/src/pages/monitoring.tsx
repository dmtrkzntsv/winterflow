import { useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { HardDrive, Server as ServerIcon } from "lucide-react";

import { FiringBanner } from "@/components/alerts/firing-banner";
import { TargetAlertsCard } from "@/components/alerts/target-alerts-card";
import { ChartEmpty } from "@/components/chart-parts";
import { DataFreshness } from "@/components/data-freshness";
import { DisconnectedNotice } from "@/components/disconnected";
import { EmptyState } from "@/components/empty-state";
import { ChartCardSkeleton, MetricChartCard, type ChartSeries } from "@/components/metric-chart";
import { AppsNowCard, DisksCard } from "@/components/monitoring/overview-cards";
import { NowStrip } from "@/components/now-strip";
import { ProcessesTab } from "@/components/monitoring/processes-tab";
import { PageHeader } from "@/components/page-header";
import { RangeMenu } from "@/components/range-menu";
import { Section } from "@/components/section";
import { Card } from "@/components/ui/card";
import { TabsContent } from "@/components/ui/tabs";
import { UnderlineTabs } from "@/components/underline-tabs";
import { useApps } from "@/context/use-apps";
import { useServers } from "@/context/use-servers";
import { useMetricsOverview, useServerMetrics } from "@/hooks/use-metrics";
import { useServerSettings } from "@/hooks/use-server-settings";
import { useTabParam } from "@/hooks/use-tab-param";
import { appLabel, hottestSensor, kpiNow, latestValue, nowItems, withNetTotal } from "@/lib/kpi";
import { serverSettingsPath } from "@/lib/routes";
import {
  chartColor,
  dockerDiskUsage,
  formatPercent,
  formatRate,
  formatSize,
  formatTemp,
  fullestDisk,
  lastPoint,
  stackApps,
  temperatureChart,
  toChartRows,
  type ChartRow,
  type DockerDF,
  type MetricPoint,
  type MetricsMode,
  type MetricsRange,
} from "@/lib/metrics";

// withPercents adds memory and swap as percentages of their totals (avg and
// peak), so both chart on one 0-100 axis.
function withPercents(points: MetricPoint[]): MetricPoint[] {
  return points.map((p) => {
    const out = { ...p };
    if (p.mem_total) {
      out.mem_pct = (100 * p.mem_used) / p.mem_total;
      out.mem_pct_max = (100 * (p.mem_used_max ?? p.mem_used)) / p.mem_total;
    }
    if (p.swap_total) {
      out.swap_pct = (100 * p.swap_used) / p.swap_total;
      out.swap_pct_max = (100 * (p.swap_used_max ?? p.swap_used)) / p.swap_total;
    }
    return out;
  });
}

// withDiskIO adds read + write as one figure, for the Disk I/O headline.
function withDiskIO(points: MetricPoint[]): MetricPoint[] {
  return points.map((p) =>
    typeof p.disk_read_bps === "number" || typeof p.disk_write_bps === "number"
      ? { ...p, disk_io_bps: (p.disk_read_bps ?? 0) + (p.disk_write_bps ?? 0) }
      : p,
  );
}

// hottestRow is the range's newest temperature row's hottest sensor, the
// stand-in when the live sample has none.
function hottestRow(rows: ChartRow[]): number | undefined {
  for (let i = rows.length - 1; i >= 0; i--) {
    const vals = Object.entries(rows[i])
      .filter(([k, v]) => k !== "t" && typeof v === "number" && Number.isFinite(v))
      .map(([, v]) => v as number);
    if (vals.length) return Math.max(...vals);
  }
  return undefined;
}

function s(key: string, label: string, i: number): ChartSeries {
  return { key, label, color: chartColor(i) };
}

const TABS = ["overview", "processes"] as const;
type Tab = (typeof TABS)[number];

// One card per row below md, two from md. Fixed rows with plots that
// fill them: cards in a row end level whether or not they carry a
// legend.
const CHART_GRID = "grid auto-rows-[18.5rem] gap-3 md:grid-cols-2";
const HOST_CHARTS = ["CPU", "Memory", "Network", "Disk I/O"];

// DockerDisk is the hourly Docker disk scan: one proportion bar of images,
// volumes and build cache, then the figures; what can be reclaimed sits beside the total.
// off: the agent says that the scan doesn't run.
function DockerDisk({ df, off }: { df: DockerDF | undefined; off: boolean }) {
  const parts = df
    ? [
        { label: "Images", value: df.images, color: chartColor(0) },
        { label: "Volumes", value: df.volumes, color: chartColor(1) },
        { label: "Build cache", value: df.build_cache, color: chartColor(2) },
      ]
    : [];
  const total = parts.reduce((a, p) => a + p.value, 0);
  return (
    <Card data-slot="widget-card" className="flex min-w-0 flex-col gap-3 p-3.5">
      <div className="flex min-h-5 items-center gap-2">
        <h3 className="truncate text-sm font-medium text-muted-foreground">Docker disk usage</h3>
        {df ? (
          <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">
            {formatSize(total)} total · {formatSize(df.reclaimable)} reclaimable
          </span>
        ) : null}
      </div>
      {df ? (
        <>
          {total > 0 ? (
            <div className="flex h-2 gap-0.5 overflow-hidden rounded-full bg-muted" aria-hidden>
              {parts.map((p) =>
                p.value > 0 ? (
                  <div key={p.label} style={{ width: `${(100 * p.value) / total}%`, backgroundColor: p.color }} />
                ) : null,
              )}
            </div>
          ) : null}
          <dl className="grid grid-cols-3 gap-x-3 gap-y-3" data-testid="docker-df">
            {parts.map((p) => (
              <div key={p.label} className="min-w-0">
                <dt className="flex items-center gap-1.5 text-xs text-muted-foreground">
                  <span aria-hidden className="size-2 shrink-0 rounded-full" style={{ backgroundColor: p.color }} />
                  {p.label}
                </dt>
                <dd className="mt-1 text-xl font-semibold tracking-tight tabular-nums">{formatSize(p.value)}</dd>
              </div>
            ))}
          </dl>
        </>
      ) : (
        <ChartEmpty icon={HardDrive} className="py-6" message={off ? "The disk scan is off." : "No disk scan yet. It runs once an hour."} />
      )}
    </Card>
  );
}

// MonitoringPage shows the active server in two tabs (spec §5), the firing
// alerts on top of both. Overview, everything in sight (nothing folded):
// one line of live figures (CPU, memory, fullest disk, load, temperature,
// network, disk I/O), then the four host charts; Storage (each disk's usage, Docker's disk use); Apps
// (what each uses now, then CPU and memory by app); System (Load, and
// Temperature where there are sensors); the server's alert rules.
// Processes: the live process list, polled only while that tab is open.
// While the agent says metrics don't run (what runs, not the stored switch,
// which may be a hand edit not applied yet), the charts keep their history
// under a line that says so, and the live line, which would be stale, goes.
// A disconnected server likewise, without its processes and alert rules.
export default function MonitoringPage() {
  const { activeServer, activeServerId } = useServers();
  const { apps, loading: appsLoading, error: appsError } = useApps();
  // 1h is served from raw samples, so it has data from the first minute;
  // coarser ranges fill in once their rollup buckets close.
  const [range, setRange] = useState<MetricsRange>("1h");
  const [mode, setMode] = useState<MetricsMode>("avg");
  const [shown, setTab] = useTabParam<Tab>(TABS, "overview");
  const { data, loading, error, updatedAt, refresh } = useServerMetrics(activeServerId, range);
  const { data: overview, refresh: refreshOverview } = useMetricsOverview();
  const settings = useServerSettings(activeServerId ?? "");
  // A disconnected server has its charts and nothing live: no figures of
  // now, no processes, no alert rules (nothing raises them).
  const left = activeServer?.disconnectedAt ?? null;
  const monitoringOff = !left && settings.answer?.monitoring?.metrics === false;

  const points = useMemo(() => withDiskIO(withNetTotal(withPercents(data?.points ?? []))), [data]);
  const names = useMemo(
    () => new Map(apps.filter((a) => a.serverId === activeServerId).map((a) => [a.id, a.name])),
    [apps, activeServerId],
  );
  // Until this server's app list has loaded, a missing name proves nothing.
  const appsKnown = !appsLoading && !appsError;

  if (!activeServerId) {
    return (
      <div className="space-y-6">
        <PageHeader title="Monitoring" />
        <EmptyState icon={ServerIcon} title="No server selected." />
      </div>
    );
  }

  const tab = left ? "overview" : shown;
  const serverName = activeServer?.name ?? "Server";
  const interval = data?.interval_seconds ?? 60;
  const rows = (fields: string[]) => toChartRows(points, interval, fields, mode);
  const temps = temperatureChart(points, interval, mode);
  const appSeries = (data?.apps ?? []).map((a, i) => s(a.app_id, appLabel(names.get(a.app_id)), i));
  // The disk scan is hourly: take the latest sample's, not the range's.
  const latest = overview?.servers?.find((o) => o.server_id === activeServerId)?.latest?.server;
  const df = dockerDiskUsage(latest?.docker_df, points);
  // Peaks of different apps do not happen at once: summing them overstates
  // the total, so in peak mode the apps are drawn as separate lines.
  const peak = mode === "peak";

  const initial = loading && !data;
  const last = lastPoint(points);
  const cpuRows = rows(["cpu", "load1"]);
  const memRows = rows(["mem_pct"]);
  const netRows = rows(["net_bps", "net_rx_bps", "net_tx_bps"]);
  // The fallback reads average buckets whatever the chart mode: read and
  // write peaks added together may not have happened at once.
  const ioRows = toChartRows(points, interval, ["disk_io_bps", "disk_read_bps", "disk_write_bps"], "avg");
  // Headline figures are live (the overview's latest sample) on every range;
  // the charts carry the trend.
  const now = kpiNow(latest, {
    cpu: latestValue(cpuRows, "cpu"),
    mem_pct: latestValue(memRows, "mem_pct"),
    net_bps: latestValue(netRows, "net_bps"),
    net_rx_bps: latestValue(netRows, "net_rx_bps"),
    net_tx_bps: latestValue(netRows, "net_tx_bps"),
    load1: latestValue(cpuRows, "load1"),
    disk_pct: latestValue(rows(["disk_pct"]), "disk_pct"),
  });
  const memTotal = latest?.mem_total ?? last?.mem_total;
  const memUsed = latest?.mem_total ? latest.mem_used : last?.mem_used;
  const hasLiveIO = typeof latest?.disk_read_bps === "number" || typeof latest?.disk_write_bps === "number";
  const ioRead = hasLiveIO ? (latest?.disk_read_bps ?? 0) : latestValue(ioRows, "disk_read_bps");
  const ioWrite = hasLiveIO ? (latest?.disk_write_bps ?? 0) : latestValue(ioRows, "disk_write_bps");
  const ioTotal = hasLiveIO ? (ioRead ?? 0) + (ioWrite ?? 0) : latestValue(ioRows, "disk_io_bps");
  const disk = fullestDisk(latest?.disks);
  const strip = nowItems({
    ...now,
    mem_used: memUsed,
    mem_total: memTotal,
    disk_mount: disk && (latest?.disks?.length ?? 0) > 1 ? disk.mount : undefined,
    io_bps: ioTotal,
    temp: hottestSensor(latest) ?? hottestRow(temps.rows),
  });

  return (
    <div className="space-y-6">
      <PageHeader
        title="Monitoring"
        subtitle={
          <span className="inline-flex flex-wrap items-center gap-x-1.5">
            <span className="font-medium text-foreground">{serverName}</span>
            {tab === "overview" ? (
              <>
                <span aria-hidden>·</span>
                <DataFreshness updatedAt={updatedAt} onRefresh={() => Promise.all([refresh(), refreshOverview()])} />
              </>
            ) : null}
          </span>
        }
        actions={
          tab === "overview" ? (
            <RangeMenu range={range} onRangeChange={setRange} mode={mode} onModeChange={setMode} />
          ) : undefined
        }
      />
      <FiringBanner serverId={activeServerId} />
      <UnderlineTabs<Tab>
        value={tab}
        onValueChange={setTab}
        label="Monitoring views"
        items={
          left
            ? [{ value: "overview", label: "Overview" }]
            : [
                { value: "overview", label: "Overview" },
                { value: "processes", label: "Processes" },
              ]
        }
      >
        <TabsContent value="overview" className="mt-6 space-y-8">
          {error ? <p className="text-sm text-destructive">{error}</p> : null}

          {left ? <DisconnectedNotice at={left} /> : null}
          {monitoringOff ? (
            <p className="rounded-xl border bg-card px-4 py-2.5 text-sm text-muted-foreground">
              Monitoring is off for this server.{" "}
              <Link
                to={serverSettingsPath(activeServerId, "agent")}
                className="font-medium text-foreground underline-offset-4 hover:underline"
              >
                Agent settings
              </Link>
            </p>
          ) : null}
          {initial || monitoringOff || left ? null : <NowStrip items={strip} />}
          {initial ? (
            <div className={CHART_GRID}>
              {HOST_CHARTS.map((t) => (
                <ChartCardSkeleton key={t} title={t} className="h-full" />
              ))}
            </div>
          ) : (
            <>
              <div className={CHART_GRID} data-testid="host-charts">
                <MetricChartCard
                  height="fill"
                  title="CPU"
                  rows={rows(["cpu"])}
                  series={[s("cpu", "CPU", 0)]}
                  format={formatPercent}
                  range={range}
                />
                <MetricChartCard
                  height="fill"
                  title="Memory"
                  rows={rows(["mem_pct", "swap_pct"])}
                  series={[s("mem_pct", "Memory", 1), s("swap_pct", "Swap", 3)]}
                  format={formatPercent}
                  range={range}
                />
                <MetricChartCard
                  height="fill"
                  title="Network"
                  rows={rows(["net_rx_bps", "net_tx_bps"])}
                  series={[s("net_rx_bps", "In", 1), s("net_tx_bps", "Out", 3)]}
                  format={formatRate}
                  range={range}
                />
                <MetricChartCard
                  height="fill"
                  title="Disk I/O"
                  rows={rows(["disk_read_bps", "disk_write_bps"])}
                  series={[s("disk_read_bps", "Read", 0), s("disk_write_bps", "Write", 2)]}
                  format={formatRate}
                  range={range}
                />
              </div>

              <Section title="Storage">
                <div className="grid gap-3 md:grid-cols-2" data-testid="storage">
                  <DisksCard disks={latest?.disks} />
                  <DockerDisk df={df} off={settings.answer?.monitoring?.disk_scan === false} />
                </div>
              </Section>

              <Section title="Apps">
                <div className="space-y-3">
                  <AppsNowCard serverId={activeServerId} series={data?.apps ?? []} names={names} namesComplete={appsKnown} />
                  <div className={CHART_GRID} data-testid="app-charts">
                    <MetricChartCard
                      height="fill"
                      title="CPU by app"
                      rows={stackApps(data?.apps ?? [], "cpu", mode)}
                      series={appSeries}
                      format={formatPercent}
                      range={range}
                      stacked={!peak}
                      lines={peak}
                    />
                    <MetricChartCard
                      height="fill"
                      title="Memory by app"
                      rows={stackApps(data?.apps ?? [], "mem_used", mode)}
                      series={appSeries}
                      format={formatSize}
                      range={range}
                      stacked={!peak}
                      lines={peak}
                    />
                  </div>
                </div>
              </Section>

              <Section title="System">
                <div className={CHART_GRID} data-testid="system-charts">
                  <MetricChartCard
                    height="fill"
                    title="Load"
                    description="Processes running or waiting for the CPU, plus those blocked on disk or network I/O, averaged over 1, 5 and 15 minutes."
                    rows={rows(["load1", "load5", "load15"])}
                    series={[s("load1", "1 min", 0), s("load5", "5 min", 1), s("load15", "15 min", 2)]}
                    format={(v) => v.toFixed(2)}
                    scale="integer"
                    range={range}
                    lines
                    // Alone (no sensors), it takes the whole row.
                    className={temps.series.length > 0 ? undefined : "md:col-span-2"}
                  />
                  {/* No temperature sensors: the chart is hidden, not empty. */}
                  {temps.series.length > 0 ? (
                    <MetricChartCard
                      height="fill"
                      title="Temperature"
                      rows={temps.rows}
                      series={temps.series}
                      format={formatTemp}
                      range={range}
                      lines
                    />
                  ) : null}
                </div>
              </Section>
            </>
          )}

          {left ? null : <TargetAlertsCard serverId={activeServerId} targetLabel={activeServer?.name ?? "this server"} />}
        </TabsContent>
        <TabsContent value="processes" className="mt-6">
          {tab === "processes" ? <ProcessesTab key={activeServerId} serverId={activeServerId} /> : null}
        </TabsContent>
      </UnderlineTabs>
    </div>
  );
}
