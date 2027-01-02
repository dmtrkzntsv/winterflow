import { useCallback, useContext, useEffect, useRef, useState } from "react";

import { NotificationsContext } from "@/context/notifications-context-base";
import type { InboxUnread } from "@/context/inbox-unread-context-base";
import { ProfileContext } from "@/context/profile-context-base";
import { alertsGet } from "@/hooks/use-alerts";
import { ALERT_NOTIFICATION, INBOX_NOTIFICATION, SETTINGS_NOTIFICATION } from "@/lib/alerts";
import { useInstance } from "@/lib/instance";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";

type EventsPage = { active?: number };

// LOCAL_USER is whoever is signed in on a connected server: there is no
// profile, and everybody there has the same Inbox.
const LOCAL_USER = "local";

// useInboxUnreadState is the signed-in user's Inbox count: how many items
// the organization's Inbox holds that nobody archived (the API's `active`,
// every server's), as twillingate counts its inbox. It reads it when
// mounted, on every alert, server_settings and inbox notification (only the
// API process that recorded a settings problem sends "alert"; an inbox
// notice is an archive or a restore), when the event stream comes back
// after a drop and when the page becomes visible (it may have missed an
// event), one read at a time (no polling: idle cost stays zero). Outside the
// providers (or signed out) it counts nothing. Only InboxUnreadProvider
// calls it, once for the whole shell; everything else reads it with
// useInboxUnread.
export function useInboxUnreadState(): InboxUnread {
  const local = useInstance().connected;
  const profileId = useContext(ProfileContext)?.profile?.user_id ?? null;
  const userId = local ? LOCAL_USER : profileId;
  // The count remembers whose it is: another user's is not shown while
  // this one's loads.
  const [loaded, setLoaded] = useState<{ userId: string; count: number } | null>(null);
  const notifications = useContext(NotificationsContext);
  const subscribe = notifications?.subscribe;
  const connected = notifications?.connected ?? false;
  // readRef asks for a read of the current user's count.
  const readRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    if (!userId) return;
    let active = true;
    const read = oneAtATime(async () => {
      try {
        const page = await withDeadline(READ_DEADLINE_MS, (signal) =>
          alertsGet<EventsPage>("get-events", { limit: "1" }, signal),
        );
        if (active) setLoaded({ userId, count: page.active ?? 0 });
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

  // A stream that connects may have missed events: one that comes back
  // after a drop, and a first one that opened after the read on mount.
  const wasConnected = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current) readRef.current?.();
    wasConnected.current = connected;
  }, [connected]);

  const refresh = useCallback(() => readRef.current?.(), []);
  return { count: loaded && loaded.userId === userId ? loaded.count : 0, refresh };
}
