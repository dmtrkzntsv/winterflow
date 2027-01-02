import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { RefreshCw, TerminalSquare } from "lucide-react";

import { RunOutputPanel } from "@/components/app-page/run-output-panel";
import { EmptyState } from "@/components/empty-state";
import { ErrorText } from "@/components/error-text";
import { FormField } from "@/components/form-field";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { RunEnvFields } from "@/components/runs/run-env-fields";
import { RunRow } from "@/components/runs/run-row";
import { RunValuesDialog } from "@/components/runs/run-values-dialog";
import { useRunHistory } from "@/components/runs/use-run-history";
import { Row, RowList, Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { useApps } from "@/context/use-apps";
import { useNotifications } from "@/context/use-notifications";
import { useServers } from "@/context/use-servers";
import {
  atLeastAsFar,
  commandsHint,
  formatDuration,
  getPublicKey,
  getRuns,
  isLive,
  missingRequired,
  paramErrors,
  quoteArg,
  runCommand,
  runTitle,
  secretArgs,
  serviceNames,
  startRefused,
  STOP_NO_ANSWER,
  STOP_UNCONFIRMED,
  stopRun,
  stopUnknown,
  type DeclaredCommand,
  type HistoryRun,
  type Run,
  type RunList,
  type RunRequest,
} from "@/lib/app-commands";
import { splitArgv } from "@/lib/argv";
import { useInstance } from "@/lib/instance";
import { getSettings, type ExecSettings } from "@/lib/server-settings";
import {
  commandRows,
  encryptEnv,
  encryptSecrets,
  envError,
  envRowError,
  envWarnings,
  inputKey,
  missingRows,
  nextRev,
  SECRET_MISSING,
  secretInArgv,
  sentRows,
  withRows,
  type EnvRow,
} from "@/lib/run-env";
import { newUUID } from "@/lib/uuid";

// A start whose outcome is unknown (no answer in time, the request broke,
// or it failed after it may have been sent: see startRefused) is looked for
// in the run list; until found it may have started.
const MAY_HAVE_STARTED = "the command may have started. Check the runs below; running it again with the same input won't start it twice.";
const UNKNOWN_START = `No answer yet: ${MAY_HAVE_STARTED}`;

// TAB_ROWS: the tab lists the live runs, then the newest ended ones, this
// many rows in all (live runs are never left out).
const TAB_ROWS = 20;
// LIVE_PAGE: live runs are read in pages this large (an app has at most 50).
const LIVE_PAGE = 100;

// MASKED stands for a secret's value on the confirm step.
const MASKED = "••••••";

function unknownStartText(e: unknown): string {
  if (e instanceof WaitTimeoutError || e instanceof TypeError) return UNKNOWN_START;
  return `${message(e, "The start failed")}: ${MAY_HAVE_STARTED}`;
}

const message = (e: unknown, fallback: string) => (e instanceof Error && e.message ? e.message : fallback);

// StartInput is what a start sends. plain holds no secret's value (it keys
// the retry with secrets' names and revs); build makes the request with
// the secrets encrypted for the server's key ("" when none has a value).
type StartInput = {
  plain: object;
  secrets: EnvRow[];
  build: (publicKey: string) => Promise<Omit<RunRequest, "run_id">>;
};

// shownRuns are the tab's rows: the live runs, then the newest ended ones,
// TAB_ROWS in all. A run the database already has as ended is not shown as
// live, and a record the agent answered since (known) that ended wins over
// a stored one still live.
function shownRuns(live: HistoryRun[] | null, ended: HistoryRun[] | null, known: Record<string, Run>): HistoryRun[] | null {
  if (!live || !ended) return null;
  const endedIds = new Set(ended.map((r) => r.run_id));
  const liveRows = live.filter((r) => !endedIds.has(r.run_id));
  const rows = [...liveRows, ...ended.slice(0, Math.max(0, TAB_ROWS - liveRows.length))];
  return rows.map((r) => {
    const k = known[r.run_id];
    return k && isLive(r) && !isLive(k) ? { ...r, ...k, server_id: r.server_id } : r;
  });
}

// newestRecord is the record to open a row with: the agent's own (a
// start, a stop, the open run's reads, its run list) when it is at least
// as far as the stored one (atLeastAsFar), so a long live run is read from
// near its end and a cut argv shows whole.
function newestRecord(run: Run, known: Run | undefined, listed: Run | undefined): Run {
  let best = run;
  for (const r of [known, listed]) if (r && atLeastAsFar(r, best)) best = r;
  return best;
}

// AppCommandsTab is the app page's Commands tab: the commands the compose
// files declare, a free-form command line with its variables, the app's
// stored runs, and the output of the run opened. The tab always opens: a
// stopped app, an offline server or an old agent replace the forms with a
// hint, a disconnected server leaves them out, and the stored runs stay
// readable.
export function AppCommandsTab({
  appId,
  serverId,
  commands,
  commandsLoading,
  running,
}: {
  appId: string;
  serverId: string;
  // commands are the declared commands (app.get's), null until read.
  commands: DeclaredCommand[] | null | undefined;
  commandsLoading: boolean;
  // running: the app has a running container.
  running: boolean;
}) {
  const { waitFor } = useNotifications();
  const { servers, statusByServer } = useServers();
  const { containersByApp } = useApps();
  const server = servers.find((s) => s.id === serverId);
  const hasExec = !!server?.features?.exec;
  // hasEnv: the agent reports its runs (the history) and takes variables.
  const hasEnv = !!server?.features?.exec_env;
  const disconnected = !!server?.disconnectedAt;
  const hint = commandsHint({ hasExec, running });
  const { oneServer } = useInstance();
  const online = oneServer || statusByServer?.[serverId] === "online";

  const [cached, setCached] = useState<ExecSettings | null>(null);
  const [list, setList] = useState<RunList | null>(null);
  const [listing, setListing] = useState(false);
  const [open, setOpen] = useState<Run | null>(null);
  // known: run records the agent answered (a start, a stop, the open
  // run's reads), newer than the database's for a moment.
  const [known, setKnown] = useState<Record<string, Run>>({});
  const [stopping, setStopping] = useState<Record<string, boolean>>({});
  const [stopErrors, setStopErrors] = useState<Record<string, string>>({});
  const [starting, setStarting] = useState<string | null>(null);
  const [startErrors, setStartErrors] = useState<Record<string, string>>({});
  const [dialog, setDialog] = useState<DeclaredCommand | null>(null);
  const [now, setNow] = useState(() => Date.now());
  // pending holds, per place (a declared command, the free-form line), the
  // start whose outcome is unknown: the same input again reuses its run id,
  // which the agent never starts twice. Its key never holds a secret.
  const pending = useRef<Record<string, { key: string; runId: string }>>({});
  // The list read last asked for wins; an older answer is dropped.
  const listSeq = useRef(0);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const usable = hint === "" && online;

  const liveRuns = useRunHistory({ serverId, appId, live: true, allPages: true, limit: LIVE_PAGE, enabled: hasEnv });
  const endedRuns = useRunHistory({ serverId, appId, live: false, limit: TAB_ROWS, enabled: hasEnv });
  const { reload: reloadLive } = liveRuns;
  const { reload: reloadEnded } = endedRuns;
  const reloadHistory = useCallback(() => {
    reloadLive();
    reloadEnded();
  }, [reloadLive, reloadEnded]);

  useEffect(() => {
    if (!hasExec) return;
    let live = true;
    getSettings(serverId).then(
      (s) => {
        if (live) setCached(s.settings.exec);
      },
      () => {},
    );
    return () => {
      live = false;
    };
  }, [serverId, hasExec]);

  // latestList is the list read asked for last: a superseded read answers
  // with it, so a caller looking for a run sees the newest list. The agent's
  // list gives the limits and live counts, and finds a start of unknown
  // outcome; the rows come from the stored history.
  const latestList = useRef<Promise<RunList | null> | null>(null);
  const loadRuns = useCallback((): Promise<RunList | null> => {
    const seq = ++listSeq.current;
    const newest = () => (latestList.current ?? Promise.resolve(null));
    const read = (async (): Promise<RunList | null> => {
      setListing(true);
      try {
        const out = await getRuns(waitFor, serverId, appId);
        if (!alive.current) return null;
        if (seq !== listSeq.current) return newest();
        setList(out);
        setNow(Date.now());
        return out;
      } catch {
        if (!alive.current) return null;
        if (seq !== listSeq.current) return newest();
        return null;
      } finally {
        if (alive.current && seq === listSeq.current) setListing(false);
      }
    })();
    latestList.current = read;
    return read;
  }, [waitFor, serverId, appId]);

  useEffect(() => {
    if (usable) void loadRuns();
  }, [usable, loadRuns]);

  // putRun records a run's newer record.
  const putRun = useCallback((run: Run) => {
    setKnown((cur) => ({ ...cur, [run.run_id]: run }));
  }, []);

  // wasLive remembers whether each followed run was live when last seen,
  // so its end is noticed once.
  const wasLive = useRef<Record<string, boolean>>({});
  const openRun = useCallback((run: Run) => {
    wasLive.current[run.run_id] = isLive(run);
    setOpen(run);
  }, []);

  // onPanelRun hears the open run's reads: the list follows, and when the
  // run ends its counts and the history are read again.
  const onPanelRun = useCallback(
    (run: Run) => {
      setNow(Date.now());
      putRun(run);
      const live = isLive(run);
      const ended = wasLive.current[run.run_id] === true && !live;
      wasLive.current[run.run_id] = live;
      if (!live) setStopping((s) => omit(s, run.run_id));
      if (ended) {
        if (usable) void loadRuns();
        reloadHistory();
      }
    },
    [putRun, loadRuns, reloadHistory, usable],
  );

  const start = async (where: string, input: StartInput): Promise<boolean> => {
    const key = inputKey(input.plain, input.secrets);
    setStarting(where);
    setStartErrors((s) => omit(s, where));
    // Encrypting comes first: nothing is sent when it fails, so a held run
    // id stays for its retry.
    let req: Omit<RunRequest, "run_id">;
    try {
      const publicKey = input.secrets.some((s) => s.value !== "") ? await getPublicKey(serverId) : "";
      req = await input.build(publicKey);
    } catch (e) {
      if (alive.current) {
        setStartErrors((s) => ({ ...s, [where]: message(e, "Couldn't encrypt the secrets") }));
        setStarting(null);
      }
      return false;
    }
    const held = pending.current[where];
    const runId = held?.key === key ? held.runId : newUUID();
    pending.current[where] = { key, runId };
    try {
      const run = await runCommand(waitFor, serverId, appId, { run_id: runId, ...req } as RunRequest);
      delete pending.current[where];
      if (!alive.current) return true;
      putRun(run);
      openRun(run);
      void loadRuns();
      reloadHistory();
      return true;
    } catch (e) {
      if (startRefused(e)) {
        // Nothing started: the next try is a new run.
        delete pending.current[where];
        if (alive.current) setStartErrors((s) => ({ ...s, [where]: message(e, "Couldn't run the command") }));
        return false;
      }
      const found = (await loadRuns())?.runs?.find((r) => r.run_id === runId);
      if (!alive.current) return false;
      if (found) {
        delete pending.current[where];
        openRun(found);
        reloadHistory();
        return true;
      }
      setStartErrors((s) => ({ ...s, [where]: unknownStartText(e) }));
      return false;
    } finally {
      if (alive.current) setStarting(null);
    }
  };

  const stop = async (runId: string) => {
    setStopping((s) => ({ ...s, [runId]: true }));
    setStopErrors((s) => omit(s, runId));
    try {
      const run = await stopRun(waitFor, serverId, appId, runId);
      if (!alive.current) return;
      putRun(run);
      setStopping((s) => omit(s, runId));
      void loadRuns();
      reloadHistory();
    } catch (e) {
      if (!alive.current) return;
      if (stopUnknown(e)) {
        // The stop may still be under way: the list (or the open run's
        // next read) tells; a list that could not be read tells nothing.
        const runs = await loadRuns();
        if (!alive.current) return;
        const found = runs?.runs?.find((r) => r.run_id === runId);
        if (!runs) setStopErrors((s) => ({ ...s, [runId]: STOP_UNCONFIRMED }));
        else if (found && isLive(found)) setStopErrors((s) => ({ ...s, [runId]: STOP_NO_ANSWER }));
        else if (found) {
          putRun(found);
          reloadHistory();
        }
      } else {
        setStopErrors((s) => ({ ...s, [runId]: message(e, "Couldn't stop the run") }));
      }
      setStopping((s) => omit(s, runId));
    }
  };

  const limits = list?.limits ?? cached;
  const header = limits
    ? list
      ? `Timeout ${formatDuration(limits.timeout_seconds)} · ${list.running_app} of ${limits.per_app} running`
      : `Timeout ${formatDuration(limits.timeout_seconds)} · up to ${limits.per_app} running`
    : "";

  const rows = shownRuns(liveRuns.runs, endedRuns.runs, known);
  const historyError = liveRuns.error || endedRuns.error;
  const shownAt = Math.max(now, liveRuns.at, endedRuns.at);
  const canStop = online && hasExec;

  return (
    <div className="space-y-8">
      {disconnected ? null : (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-sm text-muted-foreground">Run commands inside the app's containers.</p>
          {header ? (
            <p data-testid="commands-limits" className="text-xs tabular-nums text-muted-foreground">
              {header}
            </p>
          ) : null}
        </div>
      )}

      {disconnected ? null : hint ? (
        <EmptyState icon={TerminalSquare} title={hint} />
      ) : !online ? (
        <EmptyState icon={TerminalSquare} title="Server is offline" />
      ) : (
        <>
          <DeclaredSection
            commands={commands}
            loading={commandsLoading}
            starting={starting}
            asking={dialog?.name ?? null}
            onRun={(cmd) => {
              if ((cmd.params ?? []).length > 0 || cmd.confirm) setDialog(cmd);
              else void start(cmd.name, { plain: { command: cmd.name }, secrets: [], build: async () => ({ command: cmd.name }) });
            }}
            errors={startErrors}
          />
          <FreeForm
            appId={appId}
            services={serviceNames(appId, containersByApp?.[appId] ?? [], commands)}
            withEnv={hasEnv}
            busy={starting === FREE}
            locked={starting !== null}
            error={startErrors[FREE] ?? ""}
            onRun={(service, argv, env) => {
              // A secret travels as ciphertext; the key holds its name.
              const plainEnv = env.map((r) => (r.secret ? { name: r.name, secret: true } : { name: r.name, value: r.value, secret: false }));
              return start(FREE, {
                plain: env.length > 0 ? { service, argv, env: plainEnv } : { service, argv },
                secrets: env.filter((r) => r.secret),
                build: async (publicKey) => (env.length > 0 ? { service, argv, env: await encryptEnv(env, publicKey) } : { service, argv }),
              });
            }}
          />
        </>
      )}

      {open ? (
        <RunOutputPanel
          key={open.run_id}
          serverId={serverId}
          appId={appId}
          initial={open}
          commands={commands}
          online={online}
          disconnected={disconnected}
          stopping={!!stopping[open.run_id]}
          stopError={stopErrors[open.run_id] ?? ""}
          canStop={canStop}
          onStop={() => void stop(open.run_id)}
          onClose={() => setOpen(null)}
          onRun={onPanelRun}
        />
      ) : null}

      <Section
        title="Runs"
        actions={
          hasEnv ? (
            <>
              <Button variant="ghost" size="sm" asChild>
                <Link to={`/runs?${new URLSearchParams({ server: serverId, app: appId })}`}>All runs</Link>
              </Button>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => {
                  if (usable) void loadRuns();
                  reloadHistory();
                }}
                aria-label="Refresh runs"
              >
                <RefreshCw className={listing ? "size-4 animate-spin motion-reduce:animate-none" : "size-4"} />
              </Button>
            </>
          ) : undefined
        }
      >
        {!hasEnv ? (
          <p className="text-sm text-muted-foreground">
            {disconnected ? "No command history" : "Update the server's agent to see its command history"}
          </p>
        ) : (
          <>
            {historyError ? <ErrorText text={historyError} prefix="Couldn't read the runs: " /> : null}
            {!rows ? (
              historyError ? null : (
                <div className="flex justify-center py-6">
                  <Spinner />
                </div>
              )
            ) : rows.length === 0 ? (
              <p className="text-sm text-muted-foreground">No runs yet.</p>
            ) : (
              <RowList label="Runs">
                {rows.map((run) => (
                  <RunRow
                    key={run.run_id}
                    run={run}
                    title={runTitle(run, commands)}
                    now={shownAt}
                    offline={!online}
                    disconnected={disconnected}
                    canStop={canStop}
                    stopping={!!stopping[run.run_id]}
                    stopError={open?.run_id !== run.run_id ? stopErrors[run.run_id] : undefined}
                    viewing={open?.run_id === run.run_id}
                    onStop={() => void stop(run.run_id)}
                    onView={() => openRun(newestRecord(run, known[run.run_id], list?.runs?.find((r) => r.run_id === run.run_id)))}
                  />
                ))}
              </RowList>
            )}
          </>
        )}
      </Section>

      {dialog ? (
        <ParamsDialog
          key={dialog.name}
          command={dialog}
          busy={starting === dialog.name}
          error={startErrors[dialog.name] ?? ""}
          onClose={() => setDialog(null)}
          onRun={async (params, secretFields) => {
            const name = dialog.name;
            const plain = Object.keys(params).length > 0 ? { command: name, params } : { command: name };
            const ok = await start(name, {
              plain,
              secrets: secretFields,
              build: async (publicKey) => {
                const secrets = publicKey ? await encryptSecrets(secretFields, publicKey) : {};
                return Object.keys(secrets).length > 0 ? { ...plain, secrets } : plain;
              },
            });
            if (ok && alive.current) setDialog((d) => (d?.name === name ? null : d));
          }}
        />
      ) : null}
    </div>
  );
}

// FREE keys the free-form command line's start and its error.
const FREE = "\u0000free";

function omit<T>(rec: Record<string, T>, key: string): Record<string, T> {
  if (!(key in rec)) return rec;
  const next = { ...rec };
  delete next[key];
  return next;
}

// DeclaredSection lists the commands the compose files declare, each with
// Run (at once) or Run… (asks for its values or a confirm first).
function DeclaredSection({
  commands,
  loading,
  starting,
  asking,
  errors,
  onRun,
}: {
  commands: DeclaredCommand[] | null | undefined;
  loading: boolean;
  starting: string | null;
  // asking is the command whose dialog is open (its error shows there).
  asking: string | null;
  errors: Record<string, string>;
  onRun: (cmd: DeclaredCommand) => void;
}) {
  const list = commands ?? [];
  if (!loading && list.length === 0) return null;
  return (
    <Section title="Declared">
      {loading && list.length === 0 ? (
        <div className="flex justify-center py-4">
          <Spinner />
        </div>
      ) : (
        <RowList label="Declared commands">
          {list.map((cmd) => {
            const asks = (cmd.params ?? []).length > 0 || cmd.confirm;
            const label = cmd.label || cmd.name;
            return (
              <Row
                key={cmd.name}
                title={label}
                description={cmd.description}
                detail={errors[cmd.name] && asking !== cmd.name ? <ErrorText text={errors[cmd.name]} /> : undefined}
                actions={
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={starting !== null}
                    aria-label={`${asks ? "Run…" : "Run"} ${label}`}
                    onClick={() => onRun(cmd)}
                  >
                    {starting === cmd.name ? "Starting…" : asks ? "Run…" : "Run"}
                  </Button>
                }
              />
            );
          })}
        </RowList>
      )}
    </Section>
  );
}

// ArgvChips shows the arguments a command line splits into, one chip each.
function ArgvChips({ argv, label }: { argv: string[]; label: string }) {
  return (
    <ul aria-label={label} className="flex flex-wrap gap-1.5">
      {argv.map((a, i) => (
        <li key={i} className="max-w-full rounded-md border bg-muted/50 px-1.5 py-0.5 font-mono text-xs break-all">
          {a === "" ? <span className="text-muted-foreground">(empty)</span> : a}
        </li>
      ))}
    </ul>
  );
}

// Warnings lists warnings that don't block a run.
function Warnings({ items }: { items: string[] }) {
  if (items.length === 0) return null;
  return (
    <ul className="space-y-1">
      {items.map((w) => (
        <li key={w} className="text-xs text-status-warn">
          {w}
        </li>
      ))}
    </ul>
  );
}

// FreeForm runs a typed command line in a service's container. The line is
// split in the browser (quotes and backslashes only, no shell): the chips
// under it are the arguments that will run. withEnv adds variable rows; Run
// asks for the values still missing (RunValuesDialog), which become rows. A
// start that was accepted clears the secrets' values.
function FreeForm({
  appId,
  services,
  withEnv,
  busy,
  locked,
  error,
  onRun,
}: {
  appId: string;
  services: string[];
  withEnv: boolean;
  // busy: this line's start runs; locked: some start runs (one at a time).
  busy: boolean;
  locked: boolean;
  error: string;
  onRun: (service: string, argv: string[], env: EnvRow[]) => Promise<boolean>;
}) {
  const [picked, setPicked] = useState("");
  const [line, setLine] = useState("");
  const [rows, setRows] = useState<EnvRow[]>([]);
  const service = picked || services[0] || "";
  const parsed = useMemo(() => splitArgv(line), [line]);
  const argv = "argv" in parsed ? parsed.argv : [];
  const env = withEnv ? sentRows(rows) : [];
  const badRow = (r: EnvRow) => !["", SECRET_MISSING].includes(envRowError(rows, r));
  const envBad = withEnv && (env.some(badRow) || envError(rows) !== "");
  const canRun = !locked && service.trim() !== "" && argv.length > 0 && !envBad;
  const warnings = withEnv ? envWarnings(argv, rows) : [];
  // asking: the values the popup asks for (null while closed).
  const [asking, setAsking] = useState<EnvRow[] | null>(null);
  const run = (all: EnvRow[]) => {
    setRows(all);
    void onRun(service.trim(), argv, withEnv ? sentRows(all) : []).then((ok) => {
      if (ok) setRows((rs) => rs.map((r) => (r.secret ? { ...r, value: "", rev: nextRev() } : r)));
    });
  };
  const lineId = `cmd-line-${appId}`;
  const serviceId = `cmd-service-${appId}`;
  return (
    <Section title="Run a command">
      <form
        className="space-y-3 rounded-xl border bg-card p-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (!canRun) return;
          const kept = commandRows(argv, rows);
          const missing = withEnv ? missingRows(argv, kept) : [];
          if (missing.length === 0) return run(kept);
          setRows(kept);
          setAsking(missing);
        }}
      >
        <div className="flex flex-col gap-3 sm:flex-row sm:items-end">
          <div className="grid gap-1.5 sm:w-48">
            <Label htmlFor={serviceId}>Service</Label>
            {services.length > 0 ? (
              <Select value={service} onValueChange={setPicked}>
                <SelectTrigger id={serviceId} aria-label="Service">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {services.map((s) => (
                    <SelectItem key={s} value={s}>
                      {s}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            ) : (
              <Input id={serviceId} value={picked} onChange={(e) => setPicked(e.target.value)} autoComplete="off" spellCheck={false} />
            )}
          </div>
          <div className="grid flex-1 gap-1.5">
            <Label htmlFor={lineId}>Command</Label>
            <Input
              id={lineId}
              className="font-mono"
              placeholder="php occ status"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              value={line}
              onChange={(e) => setLine(e.target.value)}
            />
          </div>
          <Button type="submit" disabled={!canRun}>
            {busy ? "Starting…" : "Run"}
          </Button>
        </div>
        {"error" in parsed ? (
          <p className="text-xs text-destructive">The command has an unclosed quote.</p>
        ) : argv.length > 0 ? (
          <ArgvChips argv={argv} label="Arguments" />
        ) : (
          <p className="text-xs text-muted-foreground">
            Runs without a shell: quotes and backslashes work, $VARS, pipes and globs don't.
            {withEnv ? " {NAME} takes a variable's value." : ""}
          </p>
        )}
        {/* Locked while this line's start runs: a value typed meanwhile
            would be wiped when it is accepted. */}
        {withEnv ? <RunEnvFields idPrefix={`cmd-env-${appId}`} rows={rows} onChange={setRows} disabled={busy} /> : null}
        <Warnings items={warnings} />
        {error ? <ErrorText text={error} alert /> : null}
      </form>
      {asking && !locked ? (
        <RunValuesDialog
          argv={argv}
          rows={rows}
          missing={asking}
          onClose={() => setAsking(null)}
          onRun={(filled) => {
            setAsking(null);
            run(withRows(rows, filled));
          }}
        />
      ) : null}
    </Section>
  );
}

// ParamsDialog asks for a declared command's values (and, when it asks for
// one, a confirm) before it runs. A secret parameter is a masked field,
// kept apart from the plain values and never shown again; each edit gives
// it a new rev, and so does opening the dialog. The fields are locked while
// the start runs.
function ParamsDialog({
  command,
  busy,
  error,
  onClose,
  onRun,
}: {
  command: DeclaredCommand;
  busy: boolean;
  error: string;
  onClose: () => void;
  // params are the plain values; secrets the secret fields.
  onRun: (params: Record<string, string>, secrets: EnvRow[]) => Promise<void>;
}) {
  const params = command.params ?? [];
  const plainParams = params.filter((p) => !p.secret);
  const [values, setValues] = useState<Record<string, string>>(() =>
    Object.fromEntries(plainParams.map((p) => [p.name, p.default ?? ""])),
  );
  const [secrets, setSecrets] = useState<EnvRow[]>(() =>
    params.filter((p) => p.secret).map((p) => ({ id: p.name, name: p.name, value: "", secret: true, rev: nextRev() })),
  );
  const [checked, setChecked] = useState(false);
  const [confirming, setConfirming] = useState(params.length === 0);
  // all holds every value, for the checks only.
  const all = { ...values, ...Object.fromEntries(secrets.map((s) => [s.name, s.value])) };
  const errors = checked ? paramErrors(command, all) : {};
  const label = command.label || command.name;
  const formId = `cmd-params-${command.name}`;
  const blocked = busy || missingRequired(command, all);
  const warnings = secretArgs(command).map(secretInArgv);

  const submit = () => {
    if (blocked) return;
    setChecked(true);
    if (Object.keys(paramErrors(command, all)).length > 0) return;
    if (command.confirm && !confirming) {
      setConfirming(true);
      return;
    }
    void onRun(values, secrets);
  };

  const shown = (name: string, secret?: boolean) => {
    const v = all[name] || params.find((p) => p.name === name)?.default || "";
    if (v === "") return "(empty)";
    return secret ? MASKED : v;
  };

  return (
    <ResponsiveDialog
      open
      // Closing while a start runs leaves it running: its outcome shows in
      // the list.
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title={confirming && command.confirm ? `Run ${label}?` : label}
      description={command.description || undefined}
      footer={
        <>
          <Button
            type="button"
            variant="outline"
            onClick={() => (confirming && params.length > 0 && !busy ? setConfirming(false) : onClose())}
          >
            {busy ? "Close" : confirming && params.length > 0 ? "Back" : "Cancel"}
          </Button>
          <Button type="submit" form={formId} disabled={blocked}>
            {busy ? "Starting…" : "Run"}
          </Button>
        </>
      }
    >
      <form
        id={formId}
        className="grid gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        {confirming && command.confirm ? (
          <div className="space-y-2 text-sm">
            <p>
              This runs in the <span className="font-medium">{command.service}</span> service:
            </p>
            <p className="rounded-md border bg-muted/40 p-2 font-mono text-xs break-all">
              {(command.argv ?? []).map(quoteArg).join(" ")}
            </p>
            {params.length > 0 ? (
              <ul className="space-y-0.5 text-xs text-muted-foreground">
                {params.map((p) => (
                  <li key={p.name} className="break-all">
                    <span className="font-mono">{p.name}</span> = <span className="font-mono text-foreground">{shown(p.name, p.secret)}</span>
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        ) : (
          params.map((p) => {
            const id = `${formId}-${p.name}`;
            const hint = [p.description, p.pattern ? `Format: ${p.pattern}` : ""].filter(Boolean).join(" · ");
            const secret = secrets.find((s) => s.name === p.name);
            return (
              <FormField
                key={p.name}
                id={id}
                label={
                  <>
                    {p.name}
                    {p.required ? <span className="text-destructive"> *</span> : null}
                    {p.required ? <span className="sr-only"> (required)</span> : null}
                    {p.secret ? <span className="font-normal text-muted-foreground"> (secret)</span> : null}
                  </>
                }
                hint={hint || undefined}
                error={errors[p.name]}
              >
                {secret ? (
                  <Input
                    id={id}
                    className="font-mono"
                    type="password"
                    autoComplete="new-password"
                    autoCapitalize="off"
                    spellCheck={false}
                    disabled={busy}
                    aria-invalid={!!errors[p.name]}
                    value={secret.value}
                    onChange={(e) => {
                      const value = e.target.value;
                      setSecrets((ss) => ss.map((s) => (s.name === p.name ? { ...s, value, rev: nextRev() } : s)));
                    }}
                  />
                ) : (
                  <Input
                    id={id}
                    className="font-mono"
                    autoComplete="off"
                    autoCapitalize="off"
                    spellCheck={false}
                    disabled={busy}
                    aria-invalid={!!errors[p.name]}
                    value={values[p.name] ?? ""}
                    onChange={(e) => setValues((v) => ({ ...v, [p.name]: e.target.value }))}
                  />
                )}
              </FormField>
            );
          })
        )}
        <Warnings items={warnings} />
        {error ? <ErrorText text={error} alert /> : null}
      </form>
    </ResponsiveDialog>
  );
}
