import { useCallback, useEffect, useRef, useState } from "react";

import { useNotifications } from "@/context/use-notifications";
import { getRunHistory, type HistoryRun } from "@/lib/app-commands";

// HISTORY_POLL_MS: a visible page reads the history again this often. A
// command_run event reaches only the browsers of the API replica that
// handled it, so the event alone is not enough.
export const HISTORY_POLL_MS = 30_000;
// MAX_PAGES bounds an all-pages read (100 × 100 runs).
const MAX_PAGES = 100;

export type RunHistoryFilter = {
  serverId?: string;
  appId?: string;
  // live: the runs still running; else the ended ones.
  live: boolean;
  limit?: number;
  // allPages reads every page into one list (no more): a live run must
  // never be hidden behind "more".
  allPages?: boolean;
  // enabled: false reads nothing (a server whose agent keeps no history).
  enabled?: boolean;
};

export type RunHistory = {
  // runs: null until the first answer.
  runs: HistoryRun[] | null;
  error: string;
  // more loads the next page of ended runs; null when there is none.
  more: (() => void) | null;
  reload: () => void;
  // at is when the runs were read (0 before).
  at: number;
};

type State = { key: string; runs: HistoryRun[] | null; cursor: string; pages: number; error: string; at: number };

const runKey = (r: HistoryRun) => `${r.server_id}\u0000${r.app_id}\u0000${r.run_id}`;

// merge puts a re-read first page over the pages already loaded: the
// page's records win, the older loaded ones stay after them.
function merge(page: HistoryRun[], loaded: HistoryRun[]): HistoryRun[] {
  const seen = new Set(page.map(runKey));
  return [...page, ...loaded.filter((r) => !seen.has(runKey(r)))];
}

// useRunHistory reads the API's stored runs: on mount, on a command_run
// event in scope, every HISTORY_POLL_MS while the page is visible, when it
// becomes visible and when the event stream reconnects. One read runs at a
// time; asks that come meanwhile make one more read after it.
export function useRunHistory(f: RunHistoryFilter): RunHistory {
  const { subscribe, connected } = useNotifications();
  const { serverId, appId, live, limit, allPages = false, enabled = true } = f;
  const key = JSON.stringify([serverId ?? "", appId ?? "", live, limit ?? 0, allPages]);
  const [state, setState] = useState<State>({ key: "", runs: null, cursor: "", pages: 0, error: "", at: 0 });
  // read asks for a read of the first page(s); more for the next page.
  const readRef = useRef<(() => void) | null>(null);
  const moreRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    if (!enabled) return;
    const ctl = new AbortController();
    let running = false;
    let again = false;
    let cursor = "";
    let pages = 0;
    const filter = { serverId, appId, live, limit };

    const fail = (e: unknown) => {
      if (ctl.signal.aborted) return;
      const error = e instanceof Error && e.message ? e.message : "Couldn't read the runs";
      setState((s) => (s.key === key ? { ...s, error } : { key, runs: null, cursor: "", pages: 0, error, at: 0 }));
    };

    const readFirst = async () => {
      if (allPages) {
        const runs: HistoryRun[] = [];
        const seen = new Set<string>();
        let next = "";
        for (let i = 0; i < MAX_PAGES; i++) {
          const page = await getRunHistory({ ...filter, cursor: next || undefined }, ctl.signal);
          runs.push(...page.runs);
          if (!page.next_cursor || seen.has(page.next_cursor)) break;
          seen.add(page.next_cursor);
          next = page.next_cursor;
        }
        if (ctl.signal.aborted) return;
        cursor = "";
        pages = 1;
        setState({ key, runs, cursor: "", pages: 1, error: "", at: Date.now() });
        return;
      }
      const page = await getRunHistory(filter, ctl.signal);
      if (ctl.signal.aborted) return;
      if (pages <= 1) {
        cursor = page.next_cursor;
        pages = 1;
        setState({ key, runs: page.runs, cursor, pages: 1, error: "", at: Date.now() });
        return;
      }
      // Later pages are loaded: keep them and their cursor.
      setState((s) => ({ ...s, key, runs: merge(page.runs, s.key === key ? (s.runs ?? []) : []), error: "", at: Date.now() }));
    };

    const read = async () => {
      if (running) {
        again = true;
        return;
      }
      running = true;
      try {
        do {
          again = false;
          try {
            await readFirst();
          } catch (e) {
            fail(e);
          }
        } while (again && !ctl.signal.aborted);
      } finally {
        running = false;
      }
    };

    let loadingMore = false;
    const more = async () => {
      if (loadingMore || !cursor) return;
      loadingMore = true;
      try {
        const page = await getRunHistory({ ...filter, cursor }, ctl.signal);
        if (ctl.signal.aborted) return;
        cursor = page.next_cursor;
        pages++;
        setState((s) => ({ ...s, key, runs: merge(s.key === key ? (s.runs ?? []) : [], page.runs), cursor, pages, error: "", at: Date.now() }));
      } catch (e) {
        fail(e);
      } finally {
        loadingMore = false;
      }
    };

    readRef.current = () => void read();
    moreRef.current = () => void more();
    void read();

    const unsubscribe = subscribe((n) => {
      if (n.type !== "command_run") return;
      const p = (n.payload ?? {}) as { server_id?: string; app_id?: string };
      if (serverId && p.server_id !== serverId) return;
      // "" after a catch-up: any app of that server may have changed.
      if (appId && p.app_id && p.app_id !== appId) return;
      void read();
    });
    const visible = () => document.visibilityState === "visible";
    const timer = setInterval(() => {
      if (visible()) void read();
    }, HISTORY_POLL_MS);
    const onVisible = () => {
      if (visible()) void read();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      ctl.abort();
      unsubscribe();
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
      readRef.current = null;
      moreRef.current = null;
    };
  }, [enabled, key, serverId, appId, live, limit, allPages, subscribe]);

  // A reconnected stream may have missed events.
  const wasConnected = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current) readRef.current?.();
    wasConnected.current = connected;
  }, [connected]);

  const reload = useCallback(() => readRef.current?.(), []);
  const more = useCallback(() => moreRef.current?.(), []);
  const current = enabled && state.key === key;
  return {
    runs: current ? state.runs : null,
    error: current ? state.error : "",
    more: current && !allPages && state.cursor ? more : null,
    reload,
    at: current ? state.at : 0,
  };
}
