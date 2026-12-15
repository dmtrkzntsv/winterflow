import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { X } from "lucide-react";

import { ErrorText } from "@/components/error-text";
import { StatusPill } from "@/components/status";
import { Button } from "@/components/ui/button";
import { useNotifications } from "@/context/use-notifications";
import { formatBytes, getRun, isLive, runStatusText, runTitle, runTone, type DeclaredCommand, type Run } from "@/lib/app-commands";
import { stripAnsi } from "@/lib/ansi";

// POLL_MS is how often a live run is read again once its output is caught up.
export const POLL_MS = 2000;
// MAX_RETRY_MS bounds the wait after failed reads (2 s doubling).
const MAX_RETRY_MS = 30_000;
// SHOWN_CHARS caps the output the panel keeps on the page: a run may keep
// up to 64 MiB, which no page shows smoothly. Older output beyond it is
// hidden (and a View of a long run starts this far from its end).
export const SHOWN_CHARS = 256 * 1024;

// A piece of the shown output: text, or where the server dropped output.
type Segment = { kind: "text"; text: string } | { kind: "dropped"; bytes: number };

type View = {
  run: Run;
  segments: Segment[];
  // hidden: earlier output is not on the page (cut at SHOWN_CHARS, or never
  // read because the run was long when opened).
  hidden: boolean;
  error: string;
  now: number;
};

function textLength(segments: Segment[]): number {
  return segments.reduce((n, s) => n + (s.kind === "text" ? s.text.length : 0), 0);
}

// keepTail drops the oldest segments (and the start of the oldest text)
// until the text fits SHOWN_CHARS; it reports whether it dropped any.
function keepTail(segments: Segment[]): { segments: Segment[]; cut: boolean } {
  let excess = textLength(segments) - SHOWN_CHARS;
  if (excess <= 0) return { segments, cut: false };
  const out = [...segments];
  while (excess > 0 && out.length > 0) {
    const first = out[0];
    if (first.kind === "dropped") {
      out.shift();
      continue;
    }
    if (first.text.length <= excess) {
      excess -= first.text.length;
      out.shift();
      continue;
    }
    // Cut at the next line end past the excess, so no half line shows.
    const nl = first.text.indexOf("\n", excess);
    const at = nl === -1 || nl - excess > 4096 ? excess : nl + 1;
    out[0] = { kind: "text", text: first.text.slice(at) };
    excess = 0;
  }
  return { segments: out, cut: true };
}

function append(segments: Segment[], add: Segment): Segment[] {
  const last = segments.at(-1);
  if (add.kind === "text" && last?.kind === "text") return [...segments.slice(0, -1), { kind: "text", text: last.text + add.text }];
  return [...segments, add];
}

// RunOutputPanel follows one run: it reads the run's output from where it
// left off (by the answer's next_offset) and again every POLL_MS while the
// run is live, at once while output is left to read, never while the page
// is hidden, and stops once the run ended and its output is read. One read
// is in flight at a time; answers that come after the panel closed are
// dropped. The parent keys it by run id and owns stopping.
export function RunOutputPanel({
  serverId,
  appId,
  initial,
  commands,
  stopping,
  stopError,
  canStop,
  onStop,
  onClose,
  onRun,
}: {
  serverId: string;
  appId: string;
  // initial is the run as known when the panel opened (from a start or the
  // run list).
  initial: Run;
  commands?: DeclaredCommand[] | null;
  stopping: boolean;
  stopError: string;
  canStop: boolean;
  onStop: () => void;
  onClose: () => void;
  // onRun hears each record read, so the run list stays current.
  onRun: (run: Run) => void;
}) {
  const { waitFor } = useNotifications();
  const runId = initial.run_id;
  // A long run opened from the list is read from near its end.
  const startAt = Math.max(0, (initial.output_bytes ?? 0) - SHOWN_CHARS);
  const [view, setView] = useState<View>(() => ({
    run: initial,
    segments: [],
    hidden: startAt > 0,
    error: "",
    now: Date.now(),
  }));
  const offset = useRef(startAt);
  const carry = useRef("");
  const onRunRef = useRef(onRun);
  useLayoutEffect(() => {
    onRunRef.current = onRun;
  });
  const box = useRef<HTMLPreElement | null>(null);
  // follow: the output box is scrolled to its end, so new output keeps it
  // there; scrolled up, it stays put.
  const follow = useRef(true);

  useEffect(() => {
    let alive = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    // parked: a read is due but the page is hidden; it runs when shown.
    let parked = false;
    // failures counts failed reads in a row: the next waits longer.
    let failures = 0;

    const schedule = (ms: number) => {
      timer = setTimeout(() => void tick(), ms);
    };

    async function tick() {
      if (!alive) return;
      if (document.hidden) {
        parked = true;
        return;
      }
      const from = offset.current;
      try {
        const read = await getRun(waitFor, serverId, appId, runId, from);
        if (!alive) return;
        failures = 0;
        // Far behind (output faster than reads): skip to what the page
        // would keep anyway instead of reading everything before it.
        const behind = read.run.output_bytes - read.next_offset;
        if (behind > SHOWN_CHARS) {
          offset.current = read.run.output_bytes - SHOWN_CHARS;
          carry.current = "";
          setView((v) => ({ ...v, run: read.run, segments: [], hidden: true, error: "", now: Date.now() }));
          onRunRef.current(read.run);
          schedule(0);
          return;
        }
        const progressed = read.next_offset > from;
        const ended = !isLive(read.run);
        const more = read.next_offset < read.run.output_bytes;
        const done = ended && !(more && progressed);
        let added: Segment[] = [];
        if (read.dropped_bytes > 0) added.push({ kind: "dropped", bytes: read.dropped_bytes });
        const stripped = stripAnsi(carry.current, read.output ?? "");
        // Once the run is read to its end, a tail held back for a next
        // chunk (an escape cut short, a last CR) is dropped.
        carry.current = done ? "" : stripped.carry;
        if (stripped.text) added = [...added, { kind: "text", text: stripped.text }];
        offset.current = Math.max(from, read.next_offset);
        setView((v) => {
          let segments = v.segments;
          for (const s of added) segments = append(segments, s);
          const kept = keepTail(segments);
          return { run: read.run, segments: kept.segments, hidden: v.hidden || kept.cut, error: "", now: Date.now() };
        });
        onRunRef.current(read.run);
        if (done) return;
        schedule(more && progressed ? 0 : POLL_MS);
      } catch (e) {
        if (!alive) return;
        const message = e instanceof Error ? e.message : "Couldn't read the output";
        setView((v) => ({ ...v, error: message, now: Date.now() }));
        failures++;
        schedule(Math.min(POLL_MS * 2 ** (failures - 1), MAX_RETRY_MS));
      }
    }

    const onVisible = () => {
      if (!document.hidden && parked) {
        parked = false;
        void tick();
      }
    };
    document.addEventListener("visibilitychange", onVisible);
    void tick();
    return () => {
      alive = false;
      if (timer) clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [waitFor, serverId, appId, runId]);

  useLayoutEffect(() => {
    const el = box.current;
    if (el && follow.current) el.scrollTop = el.scrollHeight;
  }, [view.segments]);

  const { run } = view;
  const live = isLive(run);
  const title = runTitle(run, commands);
  const empty = view.segments.length === 0;

  return (
    <section aria-label="Run output" className="space-y-3 rounded-xl border bg-card p-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0 space-y-1">
          <h3 className="break-words font-mono text-sm font-medium [overflow-wrap:anywhere]">{title}</h3>
          <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
            <StatusPill status={{ tone: runTone(run), label: runStatusText(run, view.now), pulse: live }} />
            <span>{run.service}</span>
            {run.started_by ? <span>{run.started_by}</span> : null}
          </p>
        </div>
        <div className="flex items-center gap-1">
          {live && canStop ? (
            <Button variant="outline" size="sm" onClick={onStop} disabled={stopping}>
              {stopping ? "Stopping…" : "Stop"}
            </Button>
          ) : null}
          <Button variant="ghost" size="icon" onClick={onClose} aria-label="Close output">
            <X className="size-4" />
          </Button>
        </div>
      </div>
      {stopError ? <ErrorText text={stopError} prefix="Couldn't stop: " alert /> : null}
      {run.error ? <ErrorText text={run.error} /> : null}
      {view.hidden ? <p className="text-xs text-muted-foreground">Earlier output is hidden. The page shows the last {formatBytes(SHOWN_CHARS)}.</p> : null}
      {run.truncated ? (
        <p className="text-xs text-muted-foreground">The server keeps only the newest output of a run: the oldest was dropped.</p>
      ) : null}
      {run.output_lost ? <p className="text-xs text-status-bad">The output stream broke: later output is missing.</p> : null}
      <pre
        ref={box}
        data-testid="run-output"
        onScroll={(e) => {
          const el = e.currentTarget;
          follow.current = el.scrollTop + el.clientHeight >= el.scrollHeight - 8;
        }}
        className="max-h-[60vh] min-h-24 overflow-auto rounded-lg border border-console-border bg-console p-3 font-mono text-xs leading-5 break-words whitespace-pre-wrap text-console-foreground [overflow-wrap:anywhere]"
      >
        {empty ? (
          <span className="text-console-muted">{live ? "Waiting for output…" : "No output."}</span>
        ) : (
          view.segments.map((s, i) =>
            s.kind === "text" ? (
              <span key={i}>{s.text}</span>
            ) : (
              <span key={i} className="block text-console-muted">
                … {s.bytes} bytes dropped
              </span>
            ),
          )
        )}
      </pre>
      {view.error ? (
        <ErrorText text={view.error} prefix="Couldn't read the output: " suffix=" Trying again…" className="text-xs" />
      ) : null}
    </section>
  );
}
