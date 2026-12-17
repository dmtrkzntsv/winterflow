import { useCallback, useContext, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";

import { NotificationsContext } from "@/context/notifications-context-base";
import type { InboxUnread } from "@/context/inbox-unread-context-base";
import { ProfileContext } from "@/context/profile-context-base";
import { alertsGet } from "@/hooks/use-alerts";
import { ALERT_NOTIFICATION, INBOX_NOTIFICATION, SETTINGS_NOTIFICATION, type AlertEvent } from "@/lib/alerts";
import { countUnread, readInboxSeen, subscribeInboxSeen, writeInboxSeen } from "@/lib/inbox";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";

// How many of the newest events the unread count looks at (the badge says
// 99+ above 99 anyway).
export const UNREAD_SCAN = 100;

type EventsPage = { events: AlertEvent[] | null; next_cursor: string };

// useInboxUnreadState is the signed-in user's unread Inbox count. It reads
// the newest events when mounted, on every alert notification and
// server_settings event (only the API process that recorded a settings
// problem sends "alert"), on every "inbox" event (someone archived or
// restored events; the read lists active events only, so archived ones
// never count), when the event stream comes back after a drop and
// when the page becomes visible (it may have missed an event), one read at
// a time (no polling: idle cost stays zero). A first visit starts counting
// from now, so an install's old history isn't "unread". Outside the providers (or
// signed out) it counts nothing. Only InboxUnreadProvider calls it, once
// for the whole shell; everything else reads it with useInboxUnread.
export function useInboxUnreadState(): InboxUnread {
  const userId = useContext(ProfileContext)?.profile?.user_id ?? null;
  const seenAt = useSyncExternalStore(
    subscribeInboxSeen,
    () => (userId ? readInboxSeen(userId) : null),
    () => null,
  );
  // The loaded events remember whose they are: another user's are not shown
  // (nor counted) while this one's load.
  const [loaded, setLoaded] = useState<{ userId: string; events: AlertEvent[] } | null>(null);
  const events = useMemo(
    () => (loaded && loaded.userId === userId ? loaded.events : []),
    [loaded, userId],
  );
  const notifications = useContext(NotificationsContext);
  const subscribe = notifications?.subscribe;
  const connected = notifications?.connected ?? false;
  // readRef asks for a read of the current user's events.
  const readRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    if (userId && readInboxSeen(userId) === null) writeInboxSeen(userId, Date.now());
  }, [userId]);

  useEffect(() => {
    if (!userId) return;
    let active = true;
    const read = oneAtATime(async () => {
      try {
        const page = await withDeadline(READ_DEADLINE_MS, (signal) =>
          alertsGet<EventsPage>("get-events", { limit: String(UNREAD_SCAN) }, signal),
        );
        if (active) setLoaded({ userId, events: page.events ?? [] });
      } catch {
        // The badge is best effort: keep the last count.
      }
    });
    const ask = () => void read();
    readRef.current = ask;
    ask();
    const unsubscribe = subscribe?.((n) => {
      if (n.type === ALERT_NOTIFICATION || n.type === SETTINGS_NOTIFICATION || n.type === INBOX_NOTIFICATION) ask();
    });
    const onVisible = () => {
      if (document.visibilityState === "visible") ask();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      active = false;
      if (readRef.current === ask) readRef.current = null;
      unsubscribe?.();
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [userId, subscribe]);

  // A stream that comes back may have missed events; its first connection
  // follows the read on mount.
  const wasConnected = useRef(connected);
  const wasUp = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current && wasUp.current) readRef.current?.();
    wasConnected.current = connected;
    if (connected) wasUp.current = true;
  }, [connected]);

  const isUnread = useCallback(
    (createdAt: string) => seenAt !== null && Date.parse(createdAt) > seenAt,
    [seenAt],
  );
  const markAllRead = useCallback(() => {
    if (!userId) return;
    const newest = events.map((e) => Date.parse(e.created_at)).filter(Number.isFinite);
    writeInboxSeen(userId, Math.max(Date.now(), ...newest));
  }, [userId, events]);

  return { count: countUnread(events, seenAt), seenAt, isUnread, markAllRead };
}
