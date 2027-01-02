import { Fragment, useCallback, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { RefreshCw, TerminalSquare } from "lucide-react";

import { RunOutputPanel } from "@/components/app-page/run-output-panel";
import { EmptyState } from "@/components/empty-state";
import { ErrorText } from "@/components/error-text";
import { PageHeader } from "@/components/page-header";
import { RunRow } from "@/components/runs/run-row";
import { useRunHistory } from "@/components/runs/use-run-history";
import { RowList, Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { apiBase } from "@/config";
import { useNotifications } from "@/context/use-notifications";
import { useServers } from "@/context/use-servers";
import { useNow } from "@/hooks/use-now";
import { createJsonClient } from "@/lib/api";
import { atLeastAsFar, getRuns, isLive, runTitle, STOP_NO_ANSWER, STOP_UNCONFIRMED, stopRun, stopUnknown, type HistoryRun, type Run } from "@/lib/app-commands";
import { useInstance } from "@/lib/instance";
import { appPath } from "@/lib/routes";

const ALL = "all";
// LIVE_PAGE: live runs are read in pages this large, every page.
const LIVE_PAGE = 100;
// PAGE: ended runs are read this many at a time ("Load more").
const PAGE = 50;

const api = createJsonClient(apiBase);

// RunKey names a run on the page: run ids are made by clients, so two
// servers or two apps may hold the same one.
type RunKey = string;
const keyOf = (serverId: string, appId: string, runId: string): RunKey => `${serverId}\u0000${appId}\u0000${runId}`;
const runKey = (r: HistoryRun): RunKey => keyOf(r.server_id, r.app_id, r.run_id);
// Part is where a run is listed: Running or Earlier.
type Part = "running" | "earlier";

const testIdOf = (r: HistoryRun) => `run-${r.server_id}-${r.app_id}-${r.run_id}`;

const message = (e: unknown, fallback: string) => (e instanceof Error && e.message ? e.message : fallback);

function omit<T>(rec: Record<string, T>, key: string): Record<string, T> {
  if (!(key in rec)) return rec;
  const next = { ...rec };
  delete next[key];
  return next;
}

type AppEntry = { id: string; name: string };

// useServerApps reads the apps of each server in serverIds (the API's
// catalog, no agent hop), by server. An answer for a list of servers that
// changed meanwhile is dropped; again asks for one more read.
function useServerApps(serverIds: string[], again: string): Record<string, AppEntry[]> {
  const key = [...new Set(serverIds)].sort().join(",");
  const [state, setState] = useState<{ key: string; apps: Record<string, AppEntry[]> }>({ key: "", apps: {} });
  useEffect(() => {
    if (!key) return;
    let on = true;
    void Promise.all(
      key.split(",").map((id) =>
        api
          .call<{ apps?: AppEntry[] | null }>(`/api/v1/app/get-apps?${new URLSearchParams({ server_id: id })}`)
          .then((d) => [id, d?.apps ?? []] as const)
          .catch(() => [id, null] as const),
      ),
    ).then((lists) => {
      if (!on) return;
      setState((s) => {
        const apps: Record<string, AppEntry[]> = {};
        // A server that can't be read keeps what was read before.
        for (const [id, list] of lists) apps[id] = list ?? (s.key === key ? (s.apps[id] ?? []) : []);
        return { key, apps };
      });
    });
    return () => {
      on = false;
    };
  }, [key, again]);
  return state.key === key ? state.apps : {};
}

// RunsPage is /runs: the app command runs of every server (or the one in
// ?server=, the app in ?app=), from the API's stored history, so it reads
// servers that are offline too. The running ones come first, every one of
// them with Stop; the ended ones below, newest first, a page at a time.
// Opening a run shows its output (the agent's) under its row.
export default function RunsPage() {
  const { servers, statusByServer, loaded } = useServers();
  const { waitFor } = useNotifications();
  const [params, setParams] = useSearchParams();
  const serverParam = params.get("server") ?? "";
  const appId = params.get("app") ?? "";
  // A server that went away (once the list is known) reads as all servers.
  const serverId = serverParam && (servers.length === 0 || servers.some((s) => s.id === serverParam)) ? serverParam : "";
  const multi = servers.length > 1;
  const scope = serverId ? servers.filter((s) => s.id === serverId) : servers;
  const withHistory = scope.filter((s) => s.features?.exec_env);
  // A disconnected server's agent is not updated from here.
  const old = scope.filter((s) => !s.features?.exec_env && !s.disconnectedAt);
  const enabled = withHistory.length > 0;

  const liveRuns = useRunHistory({ serverId: serverId || undefined, appId: appId || undefined, live: true, allPages: true, limit: LIVE_PAGE, enabled });
  const endedRuns = useRunHistory({ serverId: serverId || undefined, appId: appId || undefined, live: false, limit: PAGE, enabled });
  const { reload: reloadLive } = liveRuns;
  const { reload: reloadEnded } = endedRuns;
  const reload = useCallback(() => {
    reloadLive();
    reloadEnded();
  }, [reloadLive, reloadEnded]);

  // known: run records the agent answered (a stop, the open run's reads),
  // newer than the database's for a moment.
  const [known, setKnown] = useState<Record<RunKey, Run>>({});
  const [stopping, setStopping] = useState<Record<RunKey, boolean>>({});
  const [stopErrors, setStopErrors] = useState<Record<RunKey, string>>({});
  // opened: the run whose output is open, under the filters it was opened
  // with (other filters close it for good).
  const filterKey = keyOf(serverId, appId, "");
  const [opened, setOpen] = useState<{ filters: string; part: Part; run: HistoryRun } | null>(null);
  if (opened && opened.filters !== filterKey) setOpen(null);
  const open = opened?.filters === filterKey ? opened.run : null;
  const openKey = open ? runKey(open) : "";
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const putRun = useCallback((key: RunKey, run: Run) => setKnown((cur) => ({ ...cur, [key]: run })), []);

  // withKnown shows a stored live run as ended once the agent said so.
  const withKnown = useCallback(
    (r: HistoryRun): HistoryRun => {
      const k = known[runKey(r)];
      return k && isLive(r) && !isLive(k) ? { ...r, ...k, server_id: r.server_id, app_id: r.app_id } : r;
    },
    [known],
  );

  const ended = endedRuns.runs;
  const endedKeys = new Set((ended ?? []).map(runKey));
  let running = liveRuns.runs ? liveRuns.runs.filter((r) => !endedKeys.has(runKey(r))).map(withKnown) : null;
  let earlier = ended;
  // The open run stays in the part it was opened in while its panel is
  // open (moving it would start the panel over), and keeps its row when a
  // read no longer lists it (it ended, beyond the pages loaded).
  if (opened && open && running && earlier) {
    const isOpen = (r: HistoryRun) => runKey(r) === openKey;
    const shown = withKnown([...running, ...earlier].find(isOpen) ?? open);
    const pin = (list: HistoryRun[]) => (list.some(isOpen) ? list.map((r) => (isOpen(r) ? shown : r)) : [shown, ...list]);
    if (opened.part === "running") {
      running = pin(running);
      earlier = earlier.filter((r) => !isOpen(r));
    } else {
      earlier = pin(earlier);
      running = running.filter((r) => !isOpen(r));
    }
  }

  const ticked = useNow();
  const now = Math.max(ticked, liveRuns.at, endedRuns.at);
  const error = liveRuns.error || endedRuns.error;
  const loading = enabled && (!running || !earlier) && !error;

  // Names of the apps of every server shown, by server; read again once for
  // an app a run names that no list has (created since).
  const asked = useRef(new Set<string>());
  const [again, setAgain] = useState("");
  const appsBy = useServerApps(scope.map((s) => s.id), again);
  const appName = (r: HistoryRun) => appsBy[r.server_id]?.find((a) => a.id === r.app_id)?.name;
  const unnamed = [...new Set([...(running ?? []), ...(earlier ?? [])].filter((r) => appsBy[r.server_id] && !appName(r)).map((r) => `${r.server_id}/${r.app_id}`))]
    .sort()
    .join(",");
  useEffect(() => {
    if (!unnamed) return;
    const fresh = unnamed.split(",").filter((k) => !asked.current.has(k));
    if (fresh.length === 0) return;
    for (const k of fresh) asked.current.add(k);
    setAgain(unnamed);
  }, [unnamed]);

  // The app list is the chosen server's (or the only one's).
  const appsServer = serverId || (servers.length === 1 ? servers[0].id : "");
  const appOptions = appsServer ? [...(appsBy[appsServer] ?? [])] : [];
  if (appId && !appOptions.some((a) => a.id === appId)) {
    const named = Object.values(appsBy)
      .flat()
      .find((a) => a.id === appId);
    appOptions.unshift({ id: appId, name: named?.name ?? appId });
  }

  const setFilter = (server: string, app: string) => {
    const next = new URLSearchParams();
    if (server) next.set("server", server);
    if (app) next.set("app", app);
    setParams(next, { replace: true });
  };

  const { oneServer } = useInstance();
  const online = (id: string) => oneServer || statusByServer?.[id] === "online";
  const disconnected = (id: string) => !!servers.find((s) => s.id === id)?.disconnectedAt;
  const canStop = (id: string) => online(id) && !!servers.find((s) => s.id === id)?.features?.exec;

  const stop = async (r: HistoryRun) => {
    const k = runKey(r);
    setStopping((s) => ({ ...s, [k]: true }));
    setStopErrors((s) => omit(s, k));
    try {
      const run = await stopRun(waitFor, r.server_id, r.app_id, r.run_id);
      if (!alive.current) return;
      putRun(k, run);
      setStopping((s) => omit(s, k));
      reload();
    } catch (e) {
      if (!alive.current) return;
      if (stopUnknown(e)) {
        // The stop may still be under way: the agent's run list (or the
        // open run's next read) tells; a list that could not be read tells
        // nothing.
        const runs = await getRuns(waitFor, r.server_id, r.app_id).catch(() => null);
        if (!alive.current) return;
        const found = runs?.runs?.find((x) => x.run_id === r.run_id);
        if (!runs) setStopErrors((s) => ({ ...s, [k]: STOP_UNCONFIRMED }));
        else if (found && isLive(found)) setStopErrors((s) => ({ ...s, [k]: STOP_NO_ANSWER }));
        else if (found) {
          putRun(k, found);
          reload();
        }
      } else {
        setStopErrors((s) => ({ ...s, [k]: message(e, "Couldn't stop the run") }));
      }
      setStopping((s) => omit(s, k));
    }
  };

  // wasLive remembers whether the open run was live when last read, so its
  // end is noticed once.
  const wasLive = useRef(false);
  const openRun = (r: HistoryRun, part: Part) => {
    const k = known[runKey(r)];
    const best = k && atLeastAsFar(k, r) ? { ...r, ...k, server_id: r.server_id, app_id: r.app_id } : r;
    wasLive.current = isLive(best);
    setOpen({ filters: filterKey, part, run: best });
  };
  const onPanelRun = useCallback(
    (key: RunKey, run: Run) => {
      putRun(key, run);
      const live = isLive(run);
      const endedNow = wasLive.current && !live;
      wasLive.current = live;
      if (!live) setStopping((s) => omit(s, key));
      if (endedNow) reload();
    },
    [putRun, reload],
  );

  const place = (r: HistoryRun) => (
    <>
      <Link to={appPath(r.server_id, r.app_id, "commands")} className="font-medium text-foreground underline-offset-4 hover:underline">
        {appName(r) ?? r.app_id}
      </Link>
      {multi ? <> · {servers.find((s) => s.id === r.server_id)?.name ?? r.server_id}</> : null}
    </>
  );

  const rowsOf = (runs: HistoryRun[], label: string, part: Part) => (
    <RowList label={label}>
      {runs.map((r) => {
        const k = runKey(r);
        const title = runTitle(r);
        return (
          <Fragment key={k}>
            <RunRow
              run={r}
              title={title}
              now={now}
              offline={!online(r.server_id)}
              disconnected={disconnected(r.server_id)}
              place={place(r)}
              canStop={canStop(r.server_id)}
              stopping={!!stopping[k]}
              stopError={openKey === k ? undefined : stopErrors[k]}
              viewing={openKey === k}
              onStop={() => void stop(r)}
              onView={() => openRun(r, part)}
              testId={testIdOf(r)}
            />
            {open && openKey === k ? (
              <li className="list-none p-3 max-sm:p-0">
                <RunOutputPanel
                  key={k}
                  serverId={open.server_id}
                  appId={open.app_id}
                  initial={open}
                  online={online(open.server_id)}
                  disconnected={disconnected(open.server_id)}
                  stopping={!!stopping[k]}
                  stopError={stopErrors[k] ?? ""}
                  canStop={canStop(open.server_id)}
                  onStop={() => void stop(r)}
                  onClose={() => setOpen(null)}
                  onRun={(run) => onPanelRun(k, run)}
                />
              </li>
            ) : null}
          </Fragment>
        );
      })}
    </RowList>
  );

  const oldLine =
    old.length === 0
      ? ""
      : scope.length === 1
        ? "Update the server's agent to see its command history"
        : old.length === 1
          ? `Update the agent of ${old[0].name} to see its command history`
          : `Update the agents of ${old.map((s) => s.name).join(", ")} to see their command history`;
  const empty = (enabled && running?.length === 0 && earlier?.length === 0 && !error) || (loaded && servers.length === 0);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Runs"
        subtitle="Commands run in the apps' containers."
        actions={
          enabled ? (
            <Button variant="ghost" size="sm" className="max-sm:h-10" onClick={reload} aria-label="Refresh runs">
              <RefreshCw className="size-4" />
            </Button>
          ) : undefined
        }
      />

      <div className="flex flex-wrap items-center gap-2">
        {multi ? (
          <Select value={serverId || ALL} onValueChange={(v) => setFilter(v === ALL ? "" : v, "")}>
            <SelectTrigger className="h-10 w-full sm:h-9 sm:w-44" aria-label="Server">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL}>All servers</SelectItem>
              {servers.map((s) => (
                <SelectItem key={s.id} value={s.id}>
                  {s.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : null}
        {appsServer || appId ? (
          <Select value={appId || ALL} onValueChange={(v) => setFilter(serverId, v === ALL ? "" : v)}>
            <SelectTrigger className="h-10 w-full sm:h-9 sm:w-44" aria-label="App">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL}>All apps</SelectItem>
              {appOptions.map((a) => (
                <SelectItem key={a.id} value={a.id}>
                  {a.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : null}
      </div>

      {oldLine ? <p className="text-sm text-muted-foreground">{oldLine}</p> : null}
      {error ? <ErrorText text={error} prefix="Couldn't read the runs: " /> : null}

      {loading ? (
        <div className="flex justify-center py-6">
          <Spinner />
        </div>
      ) : null}

      {empty ? <EmptyState icon={TerminalSquare} title="No commands have run yet" /> : null}

      {running && running.length > 0 ? <Section title="Running">{rowsOf(running, "Running", "running")}</Section> : null}

      {earlier && earlier.length > 0 ? (
        <Section title="Earlier">
          {rowsOf(earlier, "Earlier", "earlier")}
          {endedRuns.more ? (
            <Button variant="outline" size="sm" className="max-sm:h-10" onClick={endedRuns.more}>
              Load more
            </Button>
          ) : null}
        </Section>
      ) : null}
    </div>
  );
}
