import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { RefreshCw, TerminalSquare } from "lucide-react";

import { RunOutputPanel } from "@/components/app-page/run-output-panel";
import { EmptyState } from "@/components/empty-state";
import { ErrorText } from "@/components/error-text";
import { FormField } from "@/components/form-field";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { Row, RowList, Section } from "@/components/section";
import { StatusDot } from "@/components/status";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { isStandalone } from "@/config";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { useApps } from "@/context/use-apps";
import { useNotifications } from "@/context/use-notifications";
import { useServers } from "@/context/use-servers";
import {
  commandsHint,
  formatDuration,
  getRuns,
  getSettings,
  isLive,
  missingRequired,
  paramErrors,
  quoteArg,
  runCommand,
  runStatusText,
  runTitle,
  runTone,
  serviceNames,
  startRefused,
  stopRun,
  type DeclaredCommand,
  type ExecSettings,
  type Run,
  type RunList,
  type RunRequest,
} from "@/lib/app-commands";
import { splitArgv } from "@/lib/argv";
import { relativeTime } from "@/lib/utils";
import { newUUID } from "@/lib/uuid";

// A start whose outcome is unknown (no answer in time, the request broke,
// or it failed after it may have been sent: see startRefused) is looked for
// in the run list; until found it may have started.
const MAY_HAVE_STARTED = "the command may have started. Check the runs below; running it again with the same input won't start it twice.";
const UNKNOWN_START = `No answer yet: ${MAY_HAVE_STARTED}`;

function unknownStartText(e: unknown): string {
  if (e instanceof WaitTimeoutError || e instanceof TypeError) return UNKNOWN_START;
  return `${message(e, "The start failed")}: ${MAY_HAVE_STARTED}`;
}

// unknownOutcome: a stop's request may have reached the agent (no answer
// in time, or the connection broke).
function unknownOutcome(e: unknown): boolean {
  return e instanceof WaitTimeoutError || e instanceof TypeError;
}

const message = (e: unknown, fallback: string) => (e instanceof Error && e.message ? e.message : fallback);

// AppCommandsTab is the app page's Commands tab: the commands the compose
// files declare, a free-form command line, the app's kept runs, and the
// output of the run opened. Nothing polls unless a run's output is open.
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
  const hint = commandsHint({ hasExec, running });
  const online = isStandalone || statusByServer?.[serverId] === "online";

  const [cached, setCached] = useState<ExecSettings | null>(null);
  const [list, setList] = useState<RunList | null>(null);
  const [listError, setListError] = useState("");
  const [listing, setListing] = useState(false);
  const [open, setOpen] = useState<Run | null>(null);
  const [stopping, setStopping] = useState<Record<string, boolean>>({});
  const [stopErrors, setStopErrors] = useState<Record<string, string>>({});
  const [starting, setStarting] = useState<string | null>(null);
  const [startErrors, setStartErrors] = useState<Record<string, string>>({});
  const [dialog, setDialog] = useState<DeclaredCommand | null>(null);
  const [now, setNow] = useState(() => Date.now());
  // pending holds, per place (a declared command, the free-form line), the
  // start whose outcome is unknown: the same input again reuses its run id,
  // which the agent never starts twice.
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
  // with it, so a caller looking for a run sees the newest list.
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
        setListError("");
        setNow(Date.now());
        return out;
      } catch (e) {
        if (!alive.current) return null;
        if (seq !== listSeq.current) return newest();
        setListError(message(e, "Couldn't list the runs"));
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

  // putRun records a run's newer record in the list (first when new).
  const putRun = useCallback((run: Run) => {
    setList((cur) => {
      if (!cur) return cur;
      const runs = cur.runs ?? [];
      const at = runs.findIndex((r) => r.run_id === run.run_id);
      if (at === -1) return { ...cur, runs: [run, ...runs] };
      // An exec.list record may carry a cut argv: keep a full one.
      const next = runs.slice();
      next[at] = run;
      return { ...cur, runs: next };
    });
  }, []);

  // wasLive remembers whether each followed run was live when last seen,
  // so its end is noticed once.
  const wasLive = useRef<Record<string, boolean>>({});
  const openRun = useCallback((run: Run) => {
    wasLive.current[run.run_id] = isLive(run);
    setOpen(run);
  }, []);

  // onPanelRun hears the open run's reads: the list follows, and when the
  // run ends its counts are read again.
  const onPanelRun = useCallback(
    (run: Run) => {
      setNow(Date.now());
      putRun(run);
      const live = isLive(run);
      const ended = wasLive.current[run.run_id] === true && !live;
      wasLive.current[run.run_id] = live;
      if (!live) setStopping((s) => omit(s, run.run_id));
      if (ended) void loadRuns();
    },
    [putRun, loadRuns],
  );

  const start = async (where: string, req: Omit<RunRequest, "run_id">): Promise<boolean> => {
    const key = JSON.stringify(req);
    const held = pending.current[where];
    const runId = held?.key === key ? held.runId : newUUID();
    pending.current[where] = { key, runId };
    setStarting(where);
    setStartErrors((s) => omit(s, where));
    try {
      const run = await runCommand(waitFor, serverId, appId, { run_id: runId, ...req } as RunRequest);
      delete pending.current[where];
      if (!alive.current) return true;
      putRun(run);
      openRun(run);
      void loadRuns();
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
    } catch (e) {
      if (!alive.current) return;
      if (unknownOutcome(e)) {
        // The stop may still be under way: the list (or the open run's
        // next read) tells.
        const found = (await loadRuns())?.runs?.find((r) => r.run_id === runId);
        if (!alive.current) return;
        if (found && isLive(found)) setStopErrors((s) => ({ ...s, [runId]: "No answer yet: the stop may still be under way." }));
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

  if (!hasExec) return <EmptyState icon={TerminalSquare} title={hint} />;

  return (
    <div className="space-y-8">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-sm text-muted-foreground">Run commands inside the app's containers.</p>
        {header ? (
          <p data-testid="commands-limits" className="text-xs tabular-nums text-muted-foreground">
            {header}
          </p>
        ) : null}
      </div>

      {hint ? (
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
              else void start(cmd.name, { command: cmd.name });
            }}
            errors={startErrors}
          />
          <FreeForm
            appId={appId}
            services={serviceNames(appId, containersByApp?.[appId] ?? [], commands)}
            busy={starting === FREE}
            locked={starting !== null}
            error={startErrors[FREE] ?? ""}
            onRun={(service, argv) => void start(FREE, { service, argv })}
          />
          {open ? (
            <RunOutputPanel
              key={open.run_id}
              serverId={serverId}
              appId={appId}
              initial={open}
              commands={commands}
              stopping={!!stopping[open.run_id]}
              stopError={stopErrors[open.run_id] ?? ""}
              canStop
              onStop={() => void stop(open.run_id)}
              onClose={() => setOpen(null)}
              onRun={onPanelRun}
            />
          ) : null}
          <Section
            title="Runs"
            actions={
              <Button variant="ghost" size="sm" onClick={() => void loadRuns()} aria-label="Refresh runs">
                <RefreshCw className={listing ? "size-4 animate-spin motion-reduce:animate-none" : "size-4"} />
              </Button>
            }
          >
            {listError ? <ErrorText text={listError} prefix="Couldn't list the runs: " /> : null}
            {!list ? (
              listError ? null : (
                <div className="flex justify-center py-6">
                  <Spinner />
                </div>
              )
            ) : (list.runs ?? []).length === 0 ? (
              <p className="text-sm text-muted-foreground">No runs yet.</p>
            ) : (
              <RowList label="Runs">
                {(list.runs ?? []).map((run) => {
                  const name = runTitle(run, commands);
                  return (
                  <Row
                    key={run.run_id}
                    testId={`run-${run.run_id}`}
                    leading={<StatusDot tone={runTone(run)} pulse={isLive(run)} />}
                    title={<span className="font-mono">{name}</span>}
                    description={[runStatusText(run, now), run.started_by].filter(Boolean).join(" · ")}
                    detail={stopErrors[run.run_id] && open?.run_id !== run.run_id ? <ErrorText text={stopErrors[run.run_id]} prefix="Couldn't stop: " /> : undefined}
                    meta={run.started_at ? relativeTime(new Date(run.started_at), now) : undefined}
                    actions={
                      <>
                        {isLive(run) ? (
                          <Button
                            variant="outline"
                            size="sm"
                            disabled={!!stopping[run.run_id]}
                            aria-label={`${stopping[run.run_id] ? "Stopping" : "Stop"} ${name}`}
                            onClick={() => void stop(run.run_id)}
                          >
                            {stopping[run.run_id] ? "Stopping…" : "Stop"}
                          </Button>
                        ) : null}
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={`View ${name}`}
                          onClick={() => openRun(run)}
                          disabled={open?.run_id === run.run_id}
                        >
                          View
                        </Button>
                      </>
                    }
                  />
                  );
                })}
              </RowList>
            )}
          </Section>
        </>
      )}

      {dialog ? (
        <ParamsDialog
          key={dialog.name}
          command={dialog}
          busy={starting === dialog.name}
          error={startErrors[dialog.name] ?? ""}
          onClose={() => setDialog(null)}
          onRun={async (params) => {
            const name = dialog.name;
            const ok = await start(name, (dialog.params ?? []).length > 0 ? { command: name, params } : { command: name });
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

// FreeForm runs a typed command line in a service's container. The line is
// split in the browser (quotes and backslashes only, no shell): the chips
// under it are the arguments that will run.
function FreeForm({
  appId,
  services,
  busy,
  locked,
  error,
  onRun,
}: {
  appId: string;
  services: string[];
  // busy: this line's start runs; locked: some start runs (one at a time).
  busy: boolean;
  locked: boolean;
  error: string;
  onRun: (service: string, argv: string[]) => void;
}) {
  const [picked, setPicked] = useState("");
  const [line, setLine] = useState("");
  const service = picked || services[0] || "";
  const parsed = useMemo(() => splitArgv(line), [line]);
  const argv = "argv" in parsed ? parsed.argv : [];
  const canRun = !locked && service.trim() !== "" && argv.length > 0;
  const lineId = `cmd-line-${appId}`;
  const serviceId = `cmd-service-${appId}`;
  return (
    <Section title="Run a command">
      <form
        className="space-y-3 rounded-xl border bg-card p-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (canRun) onRun(service.trim(), argv);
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
          <p className="text-xs text-muted-foreground">Runs without a shell: quotes and backslashes work, $VARS, pipes and globs don't.</p>
        )}
        {error ? <ErrorText text={error} alert /> : null}
      </form>
    </Section>
  );
}

// ParamsDialog asks for a declared command's values (and, when it asks for
// one, a confirm) before it runs.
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
  onRun: (params: Record<string, string>) => Promise<void>;
}) {
  const params = command.params ?? [];
  const [values, setValues] = useState<Record<string, string>>(() =>
    Object.fromEntries(params.map((p) => [p.name, p.default ?? ""])),
  );
  const [checked, setChecked] = useState(false);
  const [confirming, setConfirming] = useState(params.length === 0);
  const errors = checked ? paramErrors(command, values) : {};
  const label = command.label || command.name;
  const formId = `cmd-params-${command.name}`;
  const blocked = busy || missingRequired(command, values);

  const submit = () => {
    if (blocked) return;
    setChecked(true);
    if (Object.keys(paramErrors(command, values)).length > 0) return;
    if (command.confirm && !confirming) {
      setConfirming(true);
      return;
    }
    void onRun(values);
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
                    <span className="font-mono">{p.name}</span> = <span className="font-mono text-foreground">{values[p.name] || p.default || "(empty)"}</span>
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        ) : (
          params.map((p) => {
            const id = `${formId}-${p.name}`;
            const hint = [p.description, p.pattern ? `Format: ${p.pattern}` : ""].filter(Boolean).join(" · ");
            return (
              <FormField
                key={p.name}
                id={id}
                label={
                  <>
                    {p.name}
                    {p.required ? <span className="text-destructive"> *</span> : null}
                    {p.required ? <span className="sr-only"> (required)</span> : null}
                  </>
                }
                hint={hint || undefined}
                error={errors[p.name]}
              >
                <Input
                  id={id}
                  className="font-mono"
                  autoComplete="off"
                  autoCapitalize="off"
                  spellCheck={false}
                  aria-invalid={!!errors[p.name]}
                  value={values[p.name] ?? ""}
                  onChange={(e) => setValues((v) => ({ ...v, [p.name]: e.target.value }))}
                />
              </FormField>
            );
          })
        )}
        {error ? <ErrorText text={error} alert /> : null}
      </form>
    </ResponsiveDialog>
  );
}
