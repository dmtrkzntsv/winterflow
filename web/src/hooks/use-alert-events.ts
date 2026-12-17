import { useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";

import { NotificationsContext } from "@/context/notifications-context-base";
import { alertsGet } from "@/hooks/use-alerts";
import { ALERT_NOTIFICATION, INBOX_NOTIFICATION, SETTINGS_NOTIFICATION, type AlertEvent } from "@/lib/alerts";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";

type Page = { events: AlertEvent[] | null; next_cursor: string };

// A reload reads as many events as the list holds (at least a page), in
// pages of at most the API's cap.
const PAGE = 50;
const MAX_PAGE = 200;

// EventKindFilter is the Inbox's All / Firing / Resolved filter ("fired" is
// the API's kind of a firing transition).
export type EventKindFilter = "all" | "fired" | "resolved";

export type AlertEventsState = {
  events: AlertEvent[];
  hasMore: boolean;
  loading: boolean;
  error: string | null;
  loadMore: () => void;
  // remove drops events from the list at once (an archive or a restore in
  // flight); the reload that follows settles it.
  remove: (ids: string[]) => void;
  // reload reads the loaded part of the list again in place, without
  // emptying it first.
  reload: () => void;
};

function eventParams(
  kind: EventKindFilter,
  serverId: string | null,
  archived: boolean,
  cursor: string,
): Record<string, string> {
  const params: Record<string, string> = {};
  if (archived) params.archived = "true";
  if (kind !== "all") params.kind = kind;
  if (serverId) params.server_id = serverId;
  if (cursor) params.cursor = cursor;
  return params;
}

// useAlertEvents is the org's alert history, newest first, filtered by kind
// and server and paged by the API's cursor. A filter change starts over. A
// response to an older request (filters changed meanwhile) is dropped
// instead of overwriting the newer list. While mounted, every "alert"
// notification and every server_settings event (a settings problem another
// API process recorded) reads the first page again, one read at a time
// with one more for a burst, and puts the events not shown yet on top
// (also while the first page itself is still loading: the two are joined
// by id). The loaded pages and the cursor stay, and there is no
// polling. Until the first page of the current filters is in, the hook shows
// no events, never the previous filters' list. A live read that lands before
// any first page did (that one failed, or is still on its way) is the first
// page: its cursor is kept, so the rest of the history can still be loaded.
// archived lists the archived events instead of the active ones. An
// "inbox" notification (someone archived or restored events) reloads the
// loaded part of the list in place, so events archived elsewhere leave it
// and restored ones come back in order; so do the page becoming visible
// and the event stream coming back (a notice reaches only the browsers of
// the API process that handled the change). Live reads and reloads run one
// at a time on one queue, so a reload never drops an event a live read
// added, and a reload drops the answer of a Load more in flight.
export function useAlertEvents(kind: EventKindFilter, serverId: string | null, archived = false): AlertEventsState {
  const key = `${kind}|${serverId ?? ""}|${archived ? "archived" : "active"}`;
  const [events, setEvents] = useState<AlertEvent[]>([]);
  const [cursor, setCursor] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  // listKey names the filters the state above belongs to.
  const [listKey, setListKey] = useState(key);
  // latest numbers page requests: only the newest may land.
  const latest = useRef(0);
  // generation numbers first-page loads: a live update read before the
  // filters changed is dropped.
  const generation = useRef(0);
  // paged: a first page of the current filters has landed, so the cursor
  // is the loaded pages' (a live read leaves it alone; without one, the
  // live read's cursor is the only way on).
  const paged = useRef(false);
  // shownKey names the filters the last first-page load was for. A live
  // read made for other filters (one queued before they changed) reads
  // nothing and changes nothing.
  const shownKey = useRef(key);

  const load = useCallback(
    async (after: string) => {
      const request = ++latest.current;
      if (!after) {
        // A first page replaces the list: the previous filter's events (and
        // its cursor) go at once, so they never show under the new filter,
        // not even when this read fails.
        generation.current++;
        shownKey.current = key;
        paged.current = false;
        setListKey(key);
        setEvents([]);
        setCursor("");
      }
      setLoading(true);
      try {
        const page = await alertsGet<Page>("get-events", eventParams(kind, serverId, archived, after));
        if (request !== latest.current) return;
        const got = page.events ?? [];
        setEvents((prev) => {
          if (after) return [...prev, ...got];
          // Events a live update added while this page was in flight stay.
          const ids = new Set(got.map((e) => e.id));
          return [...prev.filter((e) => !ids.has(e.id)), ...got];
        });
        setCursor(page.next_cursor);
        if (!after) paged.current = true;
        setError(null);
      } catch (e) {
        if (request !== latest.current) return;
        setError(e instanceof Error ? e.message : "Failed to load alerts");
      } finally {
        if (request === latest.current) setLoading(false);
      }
    },
    [kind, serverId, archived, key],
  );

  useEffect(() => {
    void load("");
  }, [load]);

  // shown is how many events the list holds, for a reload's page size.
  const shown = useRef(0);
  useEffect(() => {
    shown.current = events.length;
  }, [events]);

  const mergeNewest = useCallback(async () => {
    if (shownKey.current !== key) return;
    const gen = generation.current;
    try {
      const page = await withDeadline(READ_DEADLINE_MS, (signal) =>
        alertsGet<Page>("get-events", eventParams(kind, serverId, archived, ""), signal),
      );
      if (gen !== generation.current || shownKey.current !== key) return;
      setEvents((prev) => {
        const known = new Set(prev.map((e) => e.id));
        const fresh = (page.events ?? []).filter((e) => !known.has(e.id));
        return fresh.length > 0 ? [...fresh, ...prev] : prev;
      });
      if (!paged.current) {
        setCursor(page.next_cursor);
        paged.current = true;
      }
      setError(null);
    } catch {
      // A live update is best effort: the list stays as it is.
    }
  }, [kind, serverId, archived, key]);

  // replaceLoaded reads as many events as the list holds again, page by
  // page from the newest, and makes them the list, with the last page's
  // cursor. It lands only for the current filters and while no page was
  // asked for since; a page asked for before it (Load more in flight) is
  // dropped instead, and Load more waits while a reload is asked for
  // (reloading). Before the first page landed it is a live read: it never
  // drops a first page it could not replace.
  const replaceLoaded = useCallback(async () => {
    if (shownKey.current !== key) return;
    if (!paged.current) return mergeNewest();
    const gen = generation.current;
    const request = ++latest.current;
    const want = Math.max(PAGE, shown.current);
    const current = () => gen === generation.current && request === latest.current && shownKey.current === key;
    try {
      const got: AlertEvent[] = [];
      let next = "";
      do {
        const limit = Math.min(MAX_PAGE, want - got.length);
        const after = next;
        const page = await withDeadline(READ_DEADLINE_MS, (signal) =>
          alertsGet<Page>("get-events", { ...eventParams(kind, serverId, archived, after), limit: String(limit) }, signal),
        );
        if (!current()) return;
        got.push(...(page.events ?? []));
        next = page.next_cursor;
      } while (next !== "" && got.length < want);
      setEvents(got);
      setCursor(next);
      setError(null);
    } catch {
      // Best effort: the list stays as it is until the next notice.
    } finally {
      if (request === latest.current) setLoading(false);
    }
  }, [kind, serverId, archived, key, mergeNewest]);

  // One queue for live reads and reloads per filter: a reload asked for
  // while a read runs is the next one (and covers a live read asked for
  // meanwhile). wantReload names the filters a reload was asked for, so a
  // previous filter's queue never takes the next one's.
  const wantReload = useRef("");
  const refresh = useMemo(
    () =>
      oneAtATime(async () => {
        if (wantReload.current === key) {
          wantReload.current = "";
          await replaceLoaded();
        } else {
          await mergeNewest();
        }
      }),
    [key, mergeNewest, replaceLoaded],
  );
  const liveRead = refresh;
  // reloads counts the reloads asked for and not yet run, for the filters
  // it names: Load more waits for them (its page would be dropped by the
  // reload). A previous filter's reload still running neither holds up
  // Load more nor reads as loading on the next filter's list.
  const reloads = useRef({ key, n: 0 });
  const [reloadingKey, setReloadingKey] = useState<string | null>(null);
  const reread = useCallback(() => {
    if (reloads.current.key !== key) reloads.current = { key, n: 0 };
    const mine = reloads.current;
    wantReload.current = key;
    mine.n++;
    setReloadingKey(key);
    return refresh().finally(() => {
      mine.n--;
      if (mine.n === 0) setReloadingKey((k) => (k === key ? null : k));
    });
  }, [key, refresh]);
  const notifications = useContext(NotificationsContext);
  const subscribe = notifications?.subscribe;
  const connected = notifications?.connected ?? false;
  useEffect(() => {
    if (!subscribe) return;
    return subscribe((n) => {
      if (n.type === INBOX_NOTIFICATION) void reread();
      else if (n.type === ALERT_NOTIFICATION || n.type === SETTINGS_NOTIFICATION) void liveRead();
    });
  }, [subscribe, liveRead, reread]);
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") void reread();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [reread]);
  // A stream that connects may have missed notices: one that comes back
  // after a drop, and a first one that opened after the first page was
  // read (SSE keeps nothing for a browser that is not connected).
  const wasConnected = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current) void reread();
    wasConnected.current = connected;
  }, [connected, reread]);

  // remove changes the list only while it still shows the filters it was
  // made for (a move answered after a tab switch leaves the new tab alone).
  const remove = useCallback(
    (ids: string[]) => {
      if (shownKey.current !== key) return;
      const gone = new Set(ids);
      setEvents((prev) => prev.filter((e) => !gone.has(e.id)));
    },
    [key],
  );
  const reload = useCallback(() => void reread(), [reread]);

  const loadMore = useCallback(() => {
    if (cursor && (reloads.current.key !== key || reloads.current.n === 0)) void load(cursor);
  }, [cursor, key, load]);

  if (listKey !== key) return { events: [], hasMore: false, loading: true, error: null, loadMore, remove, reload };
  return { events, hasMore: cursor !== "", loading: loading || reloadingKey === key, error, loadMore, remove, reload };
}
