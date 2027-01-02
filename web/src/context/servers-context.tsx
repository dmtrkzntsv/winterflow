import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { useLocation, useMatch, useNavigate } from "react-router-dom";

import { useAuth } from "@/context/use-auth";
import { useNotifications } from "@/context/use-notifications";
import { apiBaseUrl } from "@/config";
import {
  INBOX_PATH,
  RUNS_PATH,
  SETTINGS_PATH,
  TEMPLATES_PATH,
  appsPath,
  monitoringPath,
  serverSettingsPath,
  type ServerSettingsSection,
} from "@/lib/routes";
import { isNavActive } from "@/lib/nav";
import { serverPath, serverRoutePattern } from "@/lib/server-paths";

import {
  ServersContext,
  type Server,
  type ServerLiveness,
} from "./servers-context-base";
import { apiFetch } from "@/lib/api";
import { SETTINGS_NOTIFICATION } from "@/lib/alerts";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";

type ServerResponse = {
  id: string;
  organization_id: string;
  name: string;
  created_at: string;
  last_seen_at: string | null;
  disconnected_at?: string | null;
  capabilities?: { name: string; value: string }[] | null;
  features?: Record<string, boolean> | null;
};

type GetServersResponse = {
  success: boolean;
  message?: string;
  data?: { servers?: ServerResponse[] | null };
};

type GetServersStatusResponse = {
  data?: { servers?: { server_id: string; liveness: ServerLiveness }[] | null };
};

const baseUrl = apiBaseUrl.endsWith("/") ? apiBaseUrl.slice(0, -1) : apiBaseUrl;
const serversEndpoint = `${baseUrl}/api/v1/server/get-servers`;
const statusEndpoint = `${baseUrl}/api/v1/server/get-servers-status`;

const toServer = (s: ServerResponse): Server => ({
  id: s.id,
  organizationId: s.organization_id,
  name: s.name,
  createdAt: s.created_at,
  lastSeenAt: s.last_seen_at,
  disconnectedAt: s.disconnected_at ?? null,
  capabilities: Object.fromEntries(
    (s.capabilities ?? []).map((c) => [c.name, c.value]),
  ),
  features: s.features ?? undefined,
});

export function ServersProvider({ children }: { children: ReactNode }) {
  const { isAuthenticated } = useAuth();
  const { subscribe, connected } = useNotifications();
  const [servers, setServers] = useState<Server[]>([]);
  // The active server comes from the URL (/server/:serverId/...). Pages
  // outside a server's scope (account, members) keep showing the last server
  // the tab looked at, falling back to the first one.
  const urlServerId = useMatch(serverRoutePattern)?.params.serverId ?? null;
  const [lastServerId, setLastServerId] = useState<string | null>(null);
  const navigate = useNavigate();
  const { pathname } = useLocation();
  const [heard, setStatusByServer] = useState<
    Record<string, ServerLiveness>
  >({});
  // A disconnected server is never online, whatever was last heard of it:
  // nothing offers to do something on it.
  const statusByServer = useMemo(() => {
    const left = servers.filter((s) => s.disconnectedAt && heard[s.id]);
    if (left.length === 0) return heard;
    const masked = Object.fromEntries(left.map((s) => [s.id, "unknown" as const]));
    return { ...heard, ...masked };
  }, [heard, servers]);
  const [loading, setLoading] = useState(true);
  const [loaded, setLoaded] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const isMountedRef = useRef(false);
  // Reads are numbered as they start; applied is the newest one whose
  // outcome is on screen. A read that ends after a newer one was applied
  // (a quiet read from before a server was added or removed, answering
  // late) changes nothing. fullReads counts the full reads under way: the
  // loading state lasts while any is.
  const readSeq = useRef(0);
  const applied = useRef(0);
  const fullReads = useRef(0);

  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
    };
  }, []);

  // fetchServers reads the servers. A quiet read (news about one of them)
  // shows no loading state and no failure. A read that fails keeps the list
  // there is, so it never empties an open page. Only a read newer than
  // the one on screen is applied.
  const fetchServers = useCallback(async (opts: { quiet?: boolean } = {}) => {
    const quiet = opts.quiet ?? false;
    if (!isAuthenticated) {
      // Reads under way are outdated: none brings the old user's list back.
      applied.current = ++readSeq.current;
      if (isMountedRef.current) {
        setServers([]);
        setStatusByServer({});
        setLoading(false);
        setError(null);
      }
      return;
    }

    const seq = ++readSeq.current;
    const newest = () => isMountedRef.current && seq > applied.current;
    if (!quiet) {
      fullReads.current++;
      if (isMountedRef.current) {
        setLoading(true);
        setError(null);
      }
    }

    try {
      const read = async (signal?: AbortSignal) => {
        const response = await apiFetch(serversEndpoint, { credentials: "include", signal });
        if (!response.ok) {
          throw new Error(`Failed to load servers: ${response.status}`);
        }
        return (await response.json()) as GetServersResponse;
      };
      // A quiet read runs one at a time: one that never answers must end.
      const result = await (quiet ? withDeadline(READ_DEADLINE_MS, read) : read());
      if (!newest()) {
        return;
      }
      applied.current = seq;
      const list = (result.data?.servers ?? []).map(toServer);
      setServers(list);
      setError(null);
    } catch (fetchError) {
      console.error("Failed to load servers", fetchError);
      if (quiet || !newest()) {
        return;
      }
      applied.current = seq;
      // The list it has stays: a page that shows a key only once is lost
      // when its server leaves the list.
      setError(
        fetchError instanceof Error
          ? fetchError.message
          : "Failed to load servers",
      );
    } finally {
      if (!quiet) {
        fullReads.current--;
        if (isMountedRef.current && fullReads.current === 0) {
          setLoading(false);
          setLoaded(true);
        }
      }
    }
  }, [isAuthenticated]);

  useEffect(() => {
    void fetchServers();
  }, [fetchServers]);

  // A server's settings changed (ingress turned on or off changes its
  // features): read the list again, quietly, one read at a time. The API
  // tells only the browsers of its own process, so a server disconnected
  // through another one is found by reading again: when the page is looked at
  // again, when the stream comes back, and when a server goes quiet, which
  // every process notices by itself.
  const reread = useRef<(() => Promise<void>) | null>(null);
  useEffect(() => {
    if (!isAuthenticated) return;
    // A read still queued when the user logs out never starts.
    let live = true;
    const read = oneAtATime(async () => {
      if (live) await fetchServers({ quiet: true });
    });
    reread.current = read;
    const unsubscribe = subscribe((n) => {
      const quiet = n.type === "server_status" && (n.payload as { liveness?: ServerLiveness } | undefined)?.liveness === "unknown";
      if (n.type === SETTINGS_NOTIFICATION || quiet) void read();
    });
    const onVisible = () => {
      if (document.visibilityState === "visible") void read();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      live = false;
      reread.current = null;
      unsubscribe();
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [isAuthenticated, subscribe, fetchServers]);

  // The stream's first connection follows the read on mount, which is enough.
  const wasConnected = useRef(connected);
  const wasUp = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current && wasUp.current) void reread.current?.();
    wasConnected.current = connected;
    wasUp.current ||= connected;
  }, [connected]);

  // Seed liveness on login and re-seed when the SSE stream (re)connects — a
  // dropped stream can miss a server_status transition. Steady-state updates
  // are pushed, not polled.
  useEffect(() => {
    if (!isAuthenticated) return;
    let cancelled = false;
    apiFetch(statusEndpoint, { credentials: "include" })
      .then((r) => (r.ok ? (r.json() as Promise<GetServersStatusResponse>) : null))
      .then((body) => {
        if (cancelled || !body) return;
        const next: Record<string, ServerLiveness> = {};
        for (const s of body.data?.servers ?? []) {
          next[s.server_id] = s.liveness;
        }
        setStatusByServer(next);
      })
      .catch(() => {
        // Seed failure is benign: SSE events will fill the map.
      });
    return () => {
      cancelled = true;
    };
  }, [isAuthenticated, connected]);

  useEffect(() => {
    if (!isAuthenticated) return;
    return subscribe((n) => {
      if (n.type !== "server_status") return;
      const p = n.payload as
        | { server_id?: string; liveness?: ServerLiveness }
        | undefined;
      if (!p?.server_id || !p.liveness) return;
      let cameOnline = false;
      setStatusByServer((prev) => {
        cameOnline =
          p.liveness === "online" && prev[p.server_id!] !== "online";
        return { ...prev, [p.server_id!]: p.liveness! };
      });
      // A server coming online often means fresh last_seen/capabilities
      // (reconnect, agent update) — re-read the durable info.
      if (cameOnline) void fetchServers();
    });
  }, [isAuthenticated, subscribe, fetchServers]);

  useEffect(() => {
    if (urlServerId) setLastServerId(urlServerId);
  }, [urlServerId]);

  const activeServer = useMemo(() => {
    const byId = (id: string | null) =>
      id ? servers.find((s) => s.id === id) : undefined;
    if (urlServerId) return byId(urlServerId) ?? null;
    return byId(lastServerId) ?? servers[0] ?? null;
  }, [servers, urlServerId, lastServerId]);
  const activeServerId = activeServer?.id ?? null;

  // selectServer moves the tab to another server. Server settings keep the
  // section (every server has each one, but a disconnected server only its
  // Overview); Monitoring stays Monitoring, and
  // the organization's pages (Inbox, Runs, Templates, the organization's
  // and the account's Settings) stay where they are with only the active
  // server changing. Every other page (Apps, an app, New app) belongs to
  // one server: the new server's Apps.
  // Its identity is stable: the current place (and navigate, whose identity
  // follows the location in a non-data router) is read through a ref, so
  // sidebar and shortcut consumers don't re-render on every navigation.
  // The ref is written in a layout effect, in the same commit as the DOM it
  // describes: a passive effect can still be pending when a click lands on
  // the first render that shows a loaded server, and the switch would read
  // the previous (empty) server list.
  const placeRef = useRef({ pathname, urlServerId, activeServerId, navigate, servers });
  useLayoutEffect(() => {
    placeRef.current = { pathname, urlServerId, activeServerId, navigate, servers };
  }, [pathname, urlServerId, activeServerId, navigate, servers]);
  const selectServer = useCallback(
    (id: string) => {
      const { pathname: at, urlServerId: inServer, activeServerId: active, navigate, servers } = placeRef.current;
      if (id === active) return;
      const orgWide = [INBOX_PATH, RUNS_PATH, TEMPLATES_PATH, SETTINGS_PATH];
      if (!inServer && orgWide.some((p) => isNavActive(at, p))) {
        setLastServerId(id);
        return;
      }
      const sub = inServer ? at.slice(serverPath(inServer).length) : "";
      if (isNavActive(sub, "/settings")) {
        const section = /^\/settings\/([^/]+)/.exec(sub)?.[1];
        const keep: ServerSettingsSection[] = ["agent", "domains", "storages", "docker"];
        const left = servers.some((s) => s.id === id && s.disconnectedAt);
        navigate(serverSettingsPath(id, left ? undefined : keep.find((k) => k === section)));
      } else if (isNavActive(sub, "/monitoring")) {
        navigate(monitoringPath(id));
      } else {
        navigate(appsPath(id));
      }
    },
    [],
  );

  const refresh = useCallback(() => fetchServers(), [fetchServers]);

  const value = useMemo(() => {
    return {
      servers,
      activeServer,
      activeServerId,
      selectServer,
      statusByServer,
      loading,
      loaded,
      error,
      refresh,
    };
  }, [
    loaded,
    servers,
    activeServer,
    activeServerId,
    selectServer,
    statusByServer,
    loading,
    error,
    refresh,
  ]);

  return (
    <ServersContext.Provider value={value}>
      {children}
    </ServersContext.Provider>
  );
}
