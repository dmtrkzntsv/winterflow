import { cloneElement, type ReactElement } from "react";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

import MonitoringPage from "@/pages/monitoring";
import { appLabel } from "@/lib/kpi";
import type { DockerDF, ServerSample, ServerSeries } from "@/lib/metrics";

const useServerMetrics = vi.fn();
const refreshServer = vi.fn(async () => {});
const refreshOverview = vi.fn(async () => {});
let data: ServerSeries | null = null;
let loading = false;
let appsLoading = false;
let latestDF: DockerDF | undefined;
let latestServer: Partial<ServerSample> | undefined;

// jsdom has no layout: a fixed-size ResponsiveContainer makes recharts draw.
vi.mock("recharts", async (importOriginal) => {
  const mod = await importOriginal<typeof import("recharts")>();
  return {
    ...mod,
    ResponsiveContainer: ({ children }: { children: ReactElement<{ width?: number; height?: number }> }) => (
      <div style={{ width: 600, height: 180 }}>{cloneElement(children, { width: 600, height: 180 })}</div>
    ),
  };
});

// left is when the server was disconnected (null: it wasn't).
const left = vi.hoisted(() => ({ at: null as string | null }));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ activeServer: { id: "s1", name: "prod-1", disconnectedAt: left.at }, activeServerId: "s1" }),
}));
vi.mock("@/context/use-apps", () => ({
  useApps: () => ({
    apps: [
      { id: "app-1", serverId: "s1", name: "Nextcloud" },
      { id: "app-2-unnamed", serverId: "s1", name: "" },
    ],
    loading: appsLoading,
    error: null,
  }),
}));
// The alert components have their own tests; here they only have to be placed.
vi.mock("@/components/alerts/target-alerts-card", () => ({
  TargetAlertsCard: (p: { serverId: string; appId?: string }) => (
    <div data-testid="alerts-card">{`${p.serverId}/${p.appId ?? ""}`}</div>
  ),
}));
vi.mock("@/components/alerts/firing-banner", () => ({
  FiringBanner: (p: { serverId: string; appId?: string }) => <div data-testid="firing-banner">{p.serverId}</div>,
}));
vi.mock("@/components/monitoring/processes-tab", () => ({
  ProcessesTab: (p: { serverId: string }) => <div data-testid="processes-tab">{p.serverId}</div>,
}));
// monitoring is what the agent last said runs (null: not reported); enabled
// the stored switch, which may be a hand edit not applied yet.
const settings = vi.hoisted(() => ({ monitoring: null as null | { metrics: boolean; disk_scan: boolean }, enabled: true }));
const settingsServer = vi.hoisted(() => vi.fn());
vi.mock("@/hooks/use-server-settings", () => ({
  useServerSettings: (id: string) => {
    settingsServer(id);
    return {
      answer: {
        settings: { exec: {}, monitoring: { enabled: settings.enabled, disk_interval_minutes: 60 } },
        problems: [],
        bases: {},
        ingress: null,
        monitoring: settings.monitoring,
        updated_at: null,
      },
      error: null,
      reload: vi.fn(),
      accept: vi.fn(),
    };
  },
}));
vi.mock("@/hooks/use-metrics", () => ({
  useServerMetrics: (...args: unknown[]) => {
    useServerMetrics(...args);
    return { data, loading, error: null, updatedAt: data ? Date.parse("2026-10-11T17:06:00") : null, refresh: refreshServer };
  },
  useMetricsOverview: () => ({
    data: {
      servers: [
        { server_id: "other", latest: { at: "", server: { docker_df: { images: 1, volumes: 1, build_cache: 1, reclaimable: 1 } } } },
        {
          server_id: "s1",
          latest: latestDF || latestServer ? { at: "", server: { ...latestServer, docker_df: latestDF } } : null,
        },
      ],
    },
    loading: false,
    error: null,
    updatedAt: null,
    refresh: refreshOverview,
  }),
}));

function fills(title: string): (string | null)[] {
  return [...screen.getByTestId(`chart-${title}`).querySelectorAll("path.recharts-area-area")].map((p) =>
    p.getAttribute("fill"),
  );
}

function renderPage() {
  return render(
    <MemoryRouter>
      <MonitoringPage />
    </MemoryRouter>,
  );
}

// Rendering every chart through recharts is slow on a busy CI box.
describe("MonitoringPage", { timeout: 20_000 }, () => {
  beforeEach(() => {
    useServerMetrics.mockClear();
    refreshServer.mockClear();
    refreshOverview.mockClear();
    loading = false;
    appsLoading = false;
    latestDF = undefined;
    latestServer = undefined;
    settings.monitoring = { metrics: true, disk_scan: true };
    settings.enabled = true;
    left.at = null;
    data = {
      interval_seconds: 60,
      points: [
        { t: 0, cpu: 5, mem_used: 1, mem_total: 4, load1: 1, "temp:Composite": 40 },
        {
          t: 60,
          cpu: 6,
          mem_used: 2,
          mem_total: 4,
          load1: 1,
          "temp:Composite": 41,
          docker_images: 1024 ** 3,
          docker_volumes: 0,
          docker_build_cache: 0,
          docker_reclaimable: 512,
        },
      ],
      apps: [{ app_id: "app-1", points: [{ t: 0, cpu: 1, mem_used: 5 }] }],
    };
  });

  it("heads the page with the server, freshness and the range, then the firing banner", () => {
    renderPage();
    const header = screen.getByRole("banner");
    expect(within(header).getByRole("heading", { level: 1, name: "Monitoring" })).toBeInTheDocument();
    expect(header).toHaveTextContent("prod-1");
    // Freshness sits in the subtitle paragraph: phrasing content only.
    expect(screen.getByTestId("data-as-of").closest("p")).not.toBeNull();
    expect(within(header).getByRole("button", { name: "Range: Last hour" })).toBeInTheDocument();
    const banner = screen.getByTestId("firing-banner");
    expect(banner).toHaveTextContent("s1");
    expect(banner.compareDocumentPosition(screen.getByTestId("chart-CPU")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("keeps a disconnected server's charts, without live figures, processes or alert rules", () => {
    left.at = "2027-01-01T10:00:00Z";
    settings.monitoring = { metrics: false, disk_scan: false };
    latestServer = { cpu: 42, mem_used: 1, mem_total: 2 };
    renderPage();
    expect(screen.getByText(/^This server was disconnected/)).toBeInTheDocument();
    const host = screen.getByTestId("host-charts");
    for (const title of ["CPU", "Memory", "Network", "Disk I/O"]) {
      expect(within(host).getByTestId(`chart-${title}`)).toBeInTheDocument();
    }
    expect(screen.getByRole("button", { name: "Range: Last hour" })).toBeInTheDocument();
    expect(screen.queryByTestId("now-strip")).not.toBeInTheDocument();
    expect(screen.queryByText(/Monitoring is off/)).not.toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Processes" })).not.toBeInTheDocument();
    expect(screen.queryByTestId("alerts-card")).not.toBeInTheDocument();
  });

  it("shows everything at once: four host cards, Storage, Apps and System, nothing folded", () => {
    renderPage();
    expect(useServerMetrics).toHaveBeenLastCalledWith("s1", "1h");
    const host = screen.getByTestId("host-charts");
    for (const title of ["CPU", "Memory", "Network", "Disk I/O"]) {
      expect(within(host).getByTestId(`chart-${title}`)).toBeInTheDocument();
    }
    const storage = screen.getByRole("region", { name: "Storage" });
    expect(within(storage).getByTestId("disks-card")).toBeInTheDocument();
    expect(within(storage).getByTestId("docker-df")).toHaveTextContent("Images1.0 GB");
    expect(storage).toHaveTextContent("512 B reclaimable");
    const apps = screen.getByRole("region", { name: "Apps" });
    expect(within(apps).getByTestId("apps-now")).toBeInTheDocument();
    for (const title of ["CPU by app", "Memory by app"]) expect(within(apps).getByTestId(`chart-${title}`)).toBeInTheDocument();
    const system = screen.getByRole("region", { name: "System" });
    for (const title of ["Load", "Temperature"]) expect(within(system).getByTestId(`chart-${title}`)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "More details" })).not.toBeInTheDocument();
    // Rates were never reported: that chart says so instead of drawing zeros.
    expect(screen.getByTestId("chart-Network")).toHaveTextContent("No data yet");
    expect(screen.getByTestId("alerts-card")).toHaveTextContent("s1/");
  });

  it("lists each disk fullest first, amber past 80% and red past 90%", () => {
    latestServer = {
      disks: [
        { mount: "/", used: 50, total: 100 },
        { mount: "/mnt/usb", used: 95, total: 100 },
        { mount: "/srv", used: 85, total: 100 },
      ],
    };
    renderPage();
    const meters = within(screen.getByTestId("disks-card")).getAllByRole("meter");
    expect(meters.map((m) => m.getAttribute("aria-label"))).toEqual(["/mnt/usb used", "/srv used", "/ used"]);
    expect(meters.map((m) => m.getAttribute("aria-valuenow"))).toEqual(["95", "85", "50"]);
    const fill = (m: HTMLElement) => (m.firstElementChild as HTMLElement).className;
    expect(fill(meters[0])).not.toBe(fill(meters[1]));
    expect(fill(meters[2])).toContain("bg-primary");
    expect(screen.getByTestId("disks-card")).toHaveTextContent("95 B of 100 B");
  });

  it("says what each app uses now, the hungriest first, each opening its app", () => {
    data!.apps = [
      { app_id: "app-2-unnamed", points: [{ t: 0, cpu: 0.04, mem_used: 2048 }] },
      { app_id: "app-1", points: [{ t: 0, cpu: 12, mem_used: 4096 }] },
      { app_id: "gone", points: [{ t: 0, cpu: 1, mem_used: 1024 }] },
    ];
    renderPage();
    const card = screen.getByTestId("apps-now");
    // An app deleted within the range is listed but opens nothing.
    expect(card).toHaveTextContent("Removed app");
    const links = within(card).getAllByRole("link");
    expect(links.map((l) => l.textContent)).toEqual(["Nextcloud", appLabel("")]);
    expect(links[0]).toHaveAttribute("href", "/server/s1/app/app-1");
    expect(card).toHaveTextContent("12%");
    expect(card).toHaveTextContent("4.0 KB");
    // An idle app reads under a tenth of a percent, not zero.
    expect(card).toHaveTextContent("<0.1%");
    expect(card).toHaveTextContent("Latest in range");
    expect(within(card).getAllByRole("columnheader").map((h) => h.textContent)).toEqual(["App", "CPU", expect.stringContaining("Memory")]);
  });

  it("stacks the charts in one column on a phone", () => {
    renderPage();
    for (const grid of [screen.getByTestId("host-charts"), within(screen.getByRole("region", { name: "Apps" })).getByTestId("app-charts")]) {
      expect(grid).toHaveClass("grid", "md:grid-cols-2");
      expect(grid).not.toHaveClass("grid-cols-2");
    }
  });

  it("colors temperature series through CSS-safe keys", () => {
    data!.points = [
      { t: 0, "temp:Core 0": 40, "temp:nvme Composite": 30 },
      { t: 60, "temp:Core 0": 41, "temp:nvme Composite": 31 },
    ];
    renderPage();
    const css = screen.getByTestId("chart-Temperature").querySelector("style")?.textContent ?? "";
    expect(css).toContain("--color-temp0:");
    expect(css).toContain("--color-temp1:");
    for (const m of css.matchAll(/(--color-[^;]*?):\s*var\(/g)) expect(m[1]).toMatch(/^--color-[A-Za-z0-9_-]+$/);
    expect(css).not.toContain("temp:");
  });

  it("explains a fresh server in plain words: no sensors, no disk scan yet, no app samples", () => {
    data = { interval_seconds: 60, points: [{ t: 0, cpu: 1 }], apps: [] };
    renderPage();
    expect(screen.getByTestId("chart-CPU by app")).toHaveTextContent("No data yet");
    expect(screen.getByTestId("apps-now")).toHaveTextContent("No app samples yet.");
    expect(screen.getByTestId("disks-card")).toHaveTextContent("No disk figures yet.");
    expect(screen.queryByTestId("chart-Temperature")).not.toBeInTheDocument();
    // Load takes the row alone without sensors.
    expect(screen.getByTestId("chart-Load")).toHaveClass("md:col-span-2");
    expect(screen.getByText("No disk scan yet. It runs once an hour.")).toBeInTheDocument();
    expect(document.body).not.toHaveTextContent(/[A-Z]{3,}_[A-Z]{3,}/);
  });

  it("says that the disk scan is off instead of when it runs", () => {
    data = { interval_seconds: 60, points: [{ t: 0, cpu: 1 }], apps: [] };
    settings.monitoring = { metrics: true, disk_scan: false };
    renderPage();
    expect(screen.getByText("The disk scan is off.")).toBeInTheDocument();
    expect(screen.queryByText(/once an hour/)).not.toBeInTheDocument();
  });

  it("shows the latest Docker disk scan whatever the range", () => {
    data!.points = [{ t: 0, cpu: 1 }]; // a coarse range without the scan
    latestDF = { images: 2 * 1024 ** 3, volumes: 0, build_cache: 0, reclaimable: 0 };
    renderPage();
    expect(screen.getByTestId("docker-df")).toHaveTextContent("Images2.0 GB");
  });

  it("draws temperatures and load as lines", () => {
    data!.points = [
      { t: 0, load1: 1, load5: 1, load15: 1, "temp:a": 40, "temp:b": 30 },
      { t: 60, load1: 2, load5: 1, load15: 1, "temp:a": 41, "temp:b": 31 },
    ];
    renderPage();
    for (const title of ["Temperature", "Load"]) {
      expect(fills(title).length).toBeGreaterThan(0);
      for (const f of fills(title)) expect(f).toBe("none");
    }
  });

  it("stacks per-app averages but draws per-app peaks as lines", async () => {
    data!.apps = [
      { app_id: "app-1", points: [{ t: 0, cpu: 1, cpu_max: 3 }, { t: 60, cpu: 2, cpu_max: 4 }] },
      { app_id: "app-2-unnamed", points: [{ t: 0, cpu: 1, cpu_max: 3 }, { t: 60, cpu: 2, cpu_max: 4 }] },
    ];
    renderPage();
    for (const f of fills("CPU by app")) expect(f).not.toBe("none");
    expect(screen.getByTestId("chart-CPU by app")).toHaveTextContent("Nextcloud");
    // A nameless app reads "Unnamed app", never its raw id.
    expect(screen.getByTestId("chart-CPU by app")).toHaveTextContent(appLabel(""));
    const chart = screen.getByTestId("chart-CPU by app");
    const shown = (chart.textContent ?? "").replace(chart.querySelector("style")?.textContent ?? "", "");
    expect(shown).not.toContain("app-2-un");
    await userEvent.click(screen.getByRole("radio", { name: "Peak" }));
    expect(fills("CPU by app").length).toBe(2);
    for (const f of fills("CPU by app")) expect(f).toBe("none");
  });

  it("refetches for a new range", async () => {
    renderPage();
    await userEvent.click(screen.getByRole("button", { name: "Range: Last hour" }));
    await userEvent.click(await screen.findByRole("menuitemradio", { name: "Last 7 days" }));
    expect(useServerMetrics).toHaveBeenLastCalledWith("s1", "7d");
  });

  it("puts every live figure on one line above the widgets, the charts carrying the trend", () => {
    data!.points = Array.from({ length: 60 }, (_, i) =>
      i < 30
        ? { t: i * 60, cpu: 10, mem_used: 1, mem_total: 4, net_rx_bps: 100, net_tx_bps: 100 }
        : { t: i * 60, cpu: 20, mem_used: 2, mem_total: 4, net_rx_bps: 1024, net_tx_bps: 1024 },
    );
    renderPage();
    const strip = screen.getByTestId("now-strip");
    // The strip comes before the first chart.
    expect(strip.compareDocumentPosition(screen.getByTestId("host-charts")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(strip).toHaveTextContent("CPU20%");
    expect(strip).toHaveTextContent("Memory50%2 B of 4 B");
    expect(strip).toHaveTextContent("Network2.0 KB/s");
    // No disk I/O series at all: no figure rather than a wild one.
    expect(strip).toHaveTextContent("Disk I/O–");
    // No sensors: no temperature.
    expect(strip).not.toHaveTextContent("Temp");
    // The charts carry no figures of their own.
    expect(screen.getByTestId("host-charts").querySelector("[data-testid=headline]")).toBeNull();
  });

  it("takes the line's figures from the live sample, not the range's last bucket", () => {
    latestServer = {
      cpu: 42,
      mem_used: 3,
      mem_total: 4,
      load1: 0.5,
      disks: [
        { mount: "/", used: 1, total: 4 },
        { mount: "/srv", used: 85, total: 100 },
      ],
      net_rx_bps: 2048,
      net_tx_bps: 0,
      disk_read_bps: 1024,
      disk_write_bps: 3072,
      temps: { "Core 0": 51, nvme: 38 },
    };
    renderPage();
    const strip = screen.getByTestId("now-strip");
    expect(strip).toHaveTextContent("CPU42%");
    expect(strip).toHaveTextContent("Memory75%3 B of 4 B");
    // The fullest disk, named when there are several, flagged past 80%.
    expect(strip).toHaveTextContent("Disk(high)85%/srv");
    expect(strip).toHaveTextContent("Load0.50");
    expect(strip).toHaveTextContent("Temp51°C");
    expect(strip).toHaveTextContent("Network2.0 KB/s");
    expect(strip).toHaveTextContent("Disk I/O4.0 KB/s");
    expect(screen.getByTestId("disks-card")).toHaveTextContent("1 B of 4 B");
    expect(screen.getByTestId("disks-card")).toHaveTextContent("25%");
  });

  it("falls back to the range for disk and disk I/O when there is no live sample, in either mode", async () => {
    data!.points = [
      { t: 0, disk_pct: 70, disk_read_bps: 1024, disk_write_bps: 1024, disk_read_bps_max: 9999, disk_write_bps_max: 9999 },
    ];
    renderPage();
    const strip = screen.getByTestId("now-strip");
    expect(strip).toHaveTextContent("Disk70%");
    expect(strip).toHaveTextContent("Disk I/O2.0 KB/s");
    await userEvent.click(screen.getByRole("radio", { name: "Peak" }));
    expect(screen.getByTestId("now-strip")).toHaveTextContent("Disk I/O2.0 KB/s");
  });

  it("names no app removed until the app list has loaded", () => {
    appsLoading = true;
    data!.apps = [{ app_id: "gone", points: [{ t: 0, cpu: 1, mem_used: 1024 }] }];
    renderPage();
    const card = screen.getByTestId("apps-now");
    expect(card).not.toHaveTextContent("Removed app");
    expect(within(card).getByRole("link")).toHaveAttribute("href", "/server/s1/app/gone");
  });

  it("states freshness and re-fetches on refresh", async () => {
    renderPage();
    expect(screen.getByTestId("data-as-of")).toHaveTextContent(/^Data as of /);
    await userEvent.click(screen.getByRole("button", { name: "Refresh data" }));
    expect(refreshServer).toHaveBeenCalledTimes(1);
    expect(refreshOverview).toHaveBeenCalledTimes(1);
  });

  it("keeps focus on the refresh button and ignores presses while refreshing", async () => {
    let finish: () => void = () => {};
    refreshServer.mockImplementationOnce(() => new Promise<void>((r) => (finish = r)));
    renderPage();
    const button = screen.getByRole("button", { name: "Refresh data" });
    button.focus();
    await userEvent.keyboard("{Enter}");
    expect(button).toHaveFocus();
    expect(button).toHaveAttribute("aria-busy", "true");
    await userEvent.keyboard("{Enter}");
    expect(refreshServer).toHaveBeenCalledTimes(1);
    finish();
    await waitFor(() => expect(button).toHaveAttribute("aria-busy", "false"));
  });

  it("shows skeletons shaped like the host cards while loading", () => {
    data = null;
    loading = true;
    renderPage();
    for (const name of ["Loading CPU", "Loading memory", "Loading network", "Loading disk I/O"]) {
      expect(screen.getByRole("status", { name })).toBeInTheDocument();
    }
    expect(screen.queryByTestId("chart-CPU")).not.toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Storage" })).not.toBeInTheDocument();
    expect(screen.getByTestId("data-as-of")).toHaveTextContent("Loading data");
  });

  it("opens the Processes tab, mounted only while selected", async () => {
    const user = userEvent.setup();
    renderPage();
    expect(screen.queryByTestId("processes-tab")).toBeNull();
    await user.click(screen.getByRole("tab", { name: "Processes" }));
    expect(screen.getByTestId("processes-tab")).toHaveTextContent("s1");
    await user.click(screen.getByRole("tab", { name: "Overview" }));
    expect(screen.queryByTestId("processes-tab")).toBeNull();
  });

  it("hides the range menu and the overview freshness on the Processes tab", async () => {
    const user = userEvent.setup();
    renderPage();
    await user.click(screen.getByRole("tab", { name: "Processes" }));
    const header = screen.getByRole("banner");
    expect(header).toHaveTextContent("prod-1");
    expect(within(header).queryByRole("button", { name: /^Range:/ })).toBeNull();
    expect(screen.queryByTestId("data-as-of")).toBeNull();
    expect(screen.queryByTestId("kpi-grid")).toBeNull();
  });

  it("charts say monitoring is off", () => {
    settings.monitoring = { metrics: false, disk_scan: false };
    settings.enabled = false;
    latestServer = { cpu: 50 };
    renderPage();
    expect(settingsServer).toHaveBeenLastCalledWith("s1");
    const note = screen.getByText("Monitoring is off for this server.");
    expect(within(note.parentElement!).getByRole("link", { name: "Agent settings" })).toHaveAttribute("href", "/server/s1/settings/agent");
    // The history stays, below the note; the live line, which would be stale, goes.
    expect(note.compareDocumentPosition(screen.getByTestId("chart-CPU")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByTestId("host-charts")).toBeInTheDocument();
    expect(screen.queryByTestId("now-strip")).not.toBeInTheDocument();
  });

  it("charts say monitoring is off only when it isn't running", () => {
    // A hand edit that turned it off isn't applied yet: it still runs.
    settings.enabled = false;
    settings.monitoring = { metrics: true, disk_scan: true };
    const view = renderPage();
    expect(screen.queryByText("Monitoring is off for this server.")).not.toBeInTheDocument();
    view.unmount();
    // One that turned it on isn't applied either: it is still off.
    settings.enabled = true;
    settings.monitoring = { metrics: false, disk_scan: true };
    const again = renderPage();
    expect(screen.getByText("Monitoring is off for this server.")).toBeInTheDocument();
    again.unmount();
    // An agent that never said: nothing.
    settings.monitoring = null;
    renderPage();
    expect(screen.queryByText("Monitoring is off for this server.")).not.toBeInTheDocument();
  });
});
