import { useCallback, useEffect, useRef, useState } from "react";

import { useNotifications } from "@/context/use-notifications";
import { getSettings, savedAnswer, type SavedSettings, type ServerSettingsAnswer } from "@/lib/server-settings";

export type ServerSettingsState = {
  // answer: null until the first read.
  answer: ServerSettingsAnswer | null;
  error: string | null;
  reload(): Promise<void>;
  // accept shows a save's answer at once; a read begun before it is
  // dropped (it may predate the save).
  accept(saved: SavedSettings): void;
};

// useServerSettings reads the API's copy of a server's settings: on mount,
// on a server_settings event for the server, when the event stream
// reconnects and when the page becomes visible (it may have missed an
// event meanwhile). The read begun last wins.
export function useServerSettings(serverId: string): ServerSettingsState {
  const { subscribe, connected } = useNotifications();
  const [state, setState] = useState<{ serverId: string; answer: ServerSettingsAnswer | null; error: string | null }>({
    serverId,
    answer: null,
    error: null,
  });
  // seq numbers the reads and the accepted saves: only the latest counts.
  const seq = useRef(0);
  const readRef = useRef<(() => Promise<void>) | null>(null);

  useEffect(() => {
    let alive = true;
    const read = async () => {
      const my = ++seq.current;
      try {
        const answer = await getSettings(serverId);
        if (alive && my === seq.current) setState({ serverId, answer, error: null });
      } catch (e) {
        if (!alive || my !== seq.current) return;
        const error = e instanceof Error && e.message ? e.message : "Couldn't read the settings";
        setState((s) => (s.serverId === serverId ? { ...s, error } : { serverId, answer: null, error }));
      }
    };
    readRef.current = read;
    void read();
    const unsubscribe = subscribe((n) => {
      if (n.type !== "server_settings") return;
      if ((n.payload as { server_id?: string } | undefined)?.server_id !== serverId) return;
      void read();
    });
    const onVisible = () => {
      if (document.visibilityState === "visible") void read();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      alive = false;
      readRef.current = null;
      unsubscribe();
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [serverId, subscribe]);

  // A reconnected stream may have missed events.
  const wasConnected = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current) void readRef.current?.();
    wasConnected.current = connected;
  }, [connected]);

  const reload = useCallback(() => readRef.current?.() ?? Promise.resolve(), []);
  const accept = useCallback(
    (saved: SavedSettings) => {
      ++seq.current;
      setState({ serverId, answer: savedAnswer(saved), error: null });
    },
    [serverId],
  );

  const mine = state.serverId === serverId;
  return { answer: mine ? state.answer : null, error: mine ? state.error : null, reload, accept };
}
