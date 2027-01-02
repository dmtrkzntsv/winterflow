import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";

import { useAuth } from "@/context/use-auth";
import { apiBaseUrl } from "@/config";
import { backoffMs } from "@/lib/backoff";
import { useInstance } from "@/lib/instance";

import {
  NotificationsContext,
  type Notification,
  type NotificationHandler,
  WaitTimeoutError,
} from "./notifications-context-base";

const base = apiBaseUrl.endsWith("/") ? apiBaseUrl.slice(0, -1) : apiBaseUrl;
const streamUrl = `${base}/api/v1/sse`;

// NotificationsProvider holds a single EventSource to the API's SSE stream and
// fans every incoming notification out to subscribers. The backend delivers
// async command results (Ref = request_id) and unsolicited status/changed
// events here; consumers (e.g. AppsProvider) subscribe to react to them.
// Results can arrive on the SSE stream BEFORE the caller has parsed its 202
// response to learn the request_id (the agent answers fast commands in ~1ms).
// Recent correlated notifications are kept briefly so waitFor can resolve from
// this buffer instead of missing an event it wasn't yet subscribed for.
const REPLAY_TTL_MS = 30000;
const REPLAY_MAX = 100;
// STREAM_CLOSED is EventSource.CLOSED: the browser no longer reconnects.
const STREAM_CLOSED = 2;

export function NotificationsProvider({ children }: { children: ReactNode }) {
  const { isAuthenticated, recheck } = useAuth();
  const { connected: onConnectedServer } = useInstance();
  const [connected, setConnected] = useState(false);
  const handlersRef = useRef<Set<NotificationHandler>>(new Set());
  const replayRef = useRef<{ n: Notification; at: number }[]>([]);

  useEffect(() => {
    // When not authenticated we open no stream; `connected` stays/returns false
    // via this effect's cleanup, so no synchronous setState is needed here.
    if (!isAuthenticated) return;

    let es: EventSource;
    let tries = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const open = () => {
      // withCredentials carries the auth cookie on same-origin connections.
      es = new EventSource(streamUrl, { withCredentials: true });
      es.onopen = () => {
        tries = 0;
        setConnected(true);
      };
      es.onerror = () => {
        // The browser auto-reconnects EventSource; just reflect the dropped state.
        setConnected(false);
        // But for good after an HTTP error, which a connected server answers
        // while it is busy (503), and when the session is gone (401: recheck
        // signs out, which ends this).
        if (!onConnectedServer || es.readyState !== STREAM_CLOSED) return;
        es.close();
        void recheck?.();
        clearTimeout(timer);
        timer = setTimeout(open, backoffMs(tries++));
      };
      es.onmessage = onMessage;
    };
    const onMessage = (event: MessageEvent<string>) => {
      let parsed: Notification;
      try {
        parsed = JSON.parse(event.data) as Notification;
      } catch {
        return;
      }
      // Buffer correlated results (unsolicited events have no ref) for
      // waitFor callers that lost the 202-vs-SSE race.
      if (parsed.ref) {
        const now = Date.now();
        const kept = replayRef.current.filter((e) => now - e.at < REPLAY_TTL_MS);
        kept.push({ n: parsed, at: now });
        replayRef.current = kept.slice(-REPLAY_MAX);
      }
      handlersRef.current.forEach((handler) => {
        try {
          handler(parsed);
        } catch {
          // A faulty subscriber must not break delivery to the others.
        }
      });
    };

    open();

    return () => {
      clearTimeout(timer);
      es.close();
      setConnected(false);
    };
  }, [isAuthenticated, onConnectedServer, recheck]);

  // subscribe and waitFor keep their identity for the provider's lifetime
  // (they read the refs, never `connected`): consumers memoize on them, and a
  // reconnect must not look like a new client to them (a template editor
  // would reload and drop its unsaved edits).
  const subscribe = useCallback((handler: NotificationHandler) => {
    handlersRef.current.add(handler);
    return () => {
      handlersRef.current.delete(handler);
    };
  }, []);

  const waitFor = useCallback(
    (requestId: string, timeoutMs = 60000) =>
      new Promise<Notification>((resolve, reject) => {
        // The result may already have arrived while the 202 response was
        // still being read — check the replay buffer before subscribing.
        const now = Date.now();
        const early = replayRef.current.find(
          (e) => e.n.ref === requestId && now - e.at < REPLAY_TTL_MS,
        );
        if (early) {
          resolve(early.n);
          return;
        }
        const unsubscribe = subscribe((n) => {
          if (n.ref !== requestId) return;
          clearTimeout(timer);
          unsubscribe();
          resolve(n);
        });
        const timer = setTimeout(() => {
          unsubscribe();
          reject(new WaitTimeoutError());
        }, timeoutMs);
      }),
    [subscribe],
  );

  const value = useMemo(
    () => ({ connected, subscribe, waitFor }),
    [connected, subscribe, waitFor],
  );

  return (
    <NotificationsContext.Provider value={value}>
      {children}
    </NotificationsContext.Provider>
  );
}
