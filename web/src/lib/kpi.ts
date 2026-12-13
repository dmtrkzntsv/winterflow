// Pure helpers behind the KPI rows, the dashboard's server cards and the
// freshness line: the newest value of a series, the live headline figures,
// relative ages and presence labels. No DOM, so they test
// in isolation.

import { niceTicks } from "@/lib/chart-scale";
import {
  formatPercent,
  formatRate,
  formatSize,
  formatTemp,
  fullestDisk,
  percentOf,
  type ChartRow,
  type MetricPoint,
  type ServerSample,
} from "@/lib/metrics";

// latestValue is the newest numeric value of field, skipping the null gap
// rows toChartRows inserts.
export function latestValue(rows: ChartRow[], field: string): number | undefined {
  for (let i = rows.length - 1; i >= 0; i--) {
    const v = rows[i][field];
    if (typeof v === "number" && Number.isFinite(v)) return v;
  }
  return undefined;
}

// A disk this full is worth a look (amber), this full a problem (red).
export const DISK_WARN = 80;
export const DISK_BAD = 90;

// diskTone is how worrying a disk this full is.
export function diskTone(pct: number | undefined): "warn" | "bad" | undefined {
  if (pct === undefined) return undefined;
  if (pct >= DISK_BAD) return "bad";
  if (pct >= DISK_WARN) return "warn";
  return undefined;
}

export type KpiNow = {
  cpu?: number;
  mem_pct?: number;
  disk_pct?: number;
  net_bps?: number;
  net_rx_bps?: number;
  net_tx_bps?: number;
  load1?: number;
};

// kpiNow is the monitoring KPI row's headline figures: the live sample
// (current on every range), each figure falling back to the range's newest
// value when the sample lacks it. 7d/30d rows are hours-old rollups, so
// they only stand in.
export function kpiNow(latest: ServerSample | undefined, fallback: KpiNow): KpiNow {
  if (!latest) return fallback;
  const disk = fullestDisk(latest.disks);
  const hasNet = typeof latest.net_rx_bps === "number" || typeof latest.net_tx_bps === "number";
  return {
    cpu: latest.cpu ?? fallback.cpu,
    mem_pct: percentOf(latest.mem_used, latest.mem_total) ?? fallback.mem_pct,
    disk_pct: (disk ? percentOf(disk.used, disk.total) : undefined) ?? fallback.disk_pct,
    net_bps: hasNet ? (latest.net_rx_bps ?? 0) + (latest.net_tx_bps ?? 0) : fallback.net_bps,
    net_rx_bps: hasNet ? (latest.net_rx_bps ?? 0) : fallback.net_rx_bps,
    net_tx_bps: hasNet ? (latest.net_tx_bps ?? 0) : fallback.net_tx_bps,
    load1: latest.load1 ?? fallback.load1,
  };
}

// NowItem is one figure of a server's live line.
export type NowItem = {
  label: string;
  value: string;
  // detail is a muted note after the value ("2.1 GB of 8 GB", "/srv").
  detail?: string;
  // warn/bad put a coloured dot before the label: worth a look, a problem.
  tone?: "warn" | "bad";
};

// NowFigures is what the live line shows, each resolved by the caller
// (Monitoring falls back to its range; the Apps page takes the sample).
export type NowFigures = KpiNow & {
  mem_used?: number;
  mem_total?: number;
  // disk_mount names the fullest disk when there are several.
  disk_mount?: string;
  io_bps?: number;
  temp?: number;
};

// hottestSensor is a sample's hottest temperature sensor.
export function hottestSensor(latest: ServerSample | undefined): number | undefined {
  const vals = Object.values(latest?.temps ?? {}).filter((v) => Number.isFinite(v));
  if (vals.length) return Math.max(...vals);
  return latest?.temp;
}

// liveFigures is the live line's figures straight from a sample.
export function liveFigures(latest: ServerSample | undefined): NowFigures {
  const disk = fullestDisk(latest?.disks);
  const hasIO = typeof latest?.disk_read_bps === "number" || typeof latest?.disk_write_bps === "number";
  return {
    ...kpiNow(latest, {}),
    mem_used: latest?.mem_used,
    mem_total: latest?.mem_total,
    disk_mount: disk && (latest?.disks?.length ?? 0) > 1 ? disk.mount : undefined,
    io_bps: hasIO ? (latest?.disk_read_bps ?? 0) + (latest?.disk_write_bps ?? 0) : undefined,
    temp: hottestSensor(latest),
  };
}

// nowItems is the live line, the same on Monitoring and the Apps page:
// CPU, memory, the fullest disk, load, the hottest sensor, network and
// disk I/O. Disk and temperature are left out when unknown (no disks, no
// sensors); the rest read "–".
export function nowItems(f: NowFigures): NowItem[] {
  const items: NowItem[] = [
    { label: "CPU", value: formatPercent(f.cpu) },
    {
      label: "Memory",
      value: formatPercent(f.mem_pct),
      detail: f.mem_total ? formatSize(f.mem_used) + " of " + formatSize(f.mem_total) : undefined,
    },
  ];
  if (f.disk_pct !== undefined) {
    items.push({ label: "Disk", value: formatPercent(f.disk_pct), detail: f.disk_mount, tone: diskTone(f.disk_pct) });
  }
  items.push({ label: "Load", value: f.load1 !== undefined ? f.load1.toFixed(2) : "–" });
  if (f.temp !== undefined) items.push({ label: "Temp", value: formatTemp(f.temp) });
  items.push({ label: "Network", value: formatRate(f.net_bps) }, { label: "Disk I/O", value: formatRate(f.io_bps) });
  return items;
}

// withNetTotal adds net_bps (and its peak), received plus sent, so the
// network KPI charts one figure. A point reporting neither stays without it.
export function withNetTotal(points: MetricPoint[]): MetricPoint[] {
  return points.map((p) => {
    if (typeof p.net_rx_bps !== "number" && typeof p.net_tx_bps !== "number") return p;
    const rx = p.net_rx_bps ?? 0;
    const tx = p.net_tx_bps ?? 0;
    return {
      ...p,
      net_bps: rx + tx,
      net_bps_max: (p.net_rx_bps_max ?? rx) + (p.net_tx_bps_max ?? tx),
    };
  });
}

// percentCeiling is a percentage sparkline's top: the round step above its
// peak, at least floor and at most 100, so an idle 3 % CPU reads as a low
// line instead of noise stretched to full height (or a flat floor at 0-100).
export function percentCeiling(rows: ChartRow[], field: string, floor = 10): number {
  const values = rows.map((r) => r[field]).filter((v): v is number => typeof v === "number" && Number.isFinite(v));
  const top = niceTicks(values).at(-1) ?? 100;
  return Math.min(100, Math.max(floor, top));
}

// formatAge renders an elapsed time compactly: "just now" under a minute,
// then "5m", "3h", "2d".
export function formatAge(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return "just now";
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h`;
  return `${Math.floor(h / 24)}d`;
}

// lastSeenText is a server's "last seen 5m ago" (or "last seen just now"),
// from the timestamp itself. Empty for a server that never connected.
export function lastSeenText(lastSeenAt: string | null, now: number): string {
  const seen = lastSeenAt ? new Date(lastSeenAt).getTime() : NaN;
  if (Number.isNaN(seen)) return "";
  const age = formatAge(now - seen);
  return age === "just now" ? "last seen just now" : `last seen ${age} ago`;
}

// formatClock renders a freshness time: "05:06 PM".
export function formatClock(ms: number): string {
  return new Date(ms).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
}

// appLabel is an app's name for the UI. An app not reconciled yet has none
// and is never shown by its raw id.
export function appLabel(name: string | undefined | null): string {
  return name?.trim() || "Unnamed app";
}
