// The organization's Cloudflare account and what its servers publish
// through their tunnels (internal/domain/usecase/cloudflare): the wire
// types, the calls, the words of a status, and the two reads the pages use.
import { useCallback, useEffect, useRef, useState } from "react";

import { apiBase } from "@/config";
import { useNotifications } from "@/context/use-notifications";
import { usePageVisible } from "@/hooks/use-page-visible";
import { createJsonClient, jsonPost } from "@/lib/api";
import { useInstance } from "@/lib/instance";
import { oneAtATime, READ_DEADLINE_MS, withDeadline } from "@/lib/one-at-a-time";
import type { StatusInfo } from "@/lib/status";

export type CloudflareZone = { id: string; name: string; status: string };

// ConnectionState: "" without a connection; "unauthorized" when Cloudflare
// refused the token or the access; "disconnecting" while what Winterflow made there is
// being removed.
export type ConnectionState = "" | "active" | "unauthorized" | "disconnecting";

// DNSRecord is a record as Cloudflare shows it. Those in the way of an
// address go back to replaceRecords unchanged.
export type DNSRecord = {
  id: string;
  type: string;
  name: string;
  content: string;
  comment: string;
  proxied: boolean;
  modified_on: string;
};

export type PublicationState =
  | "publishing"
  | "connecting"
  | "live"
  | "conflict"
  | "unclaimed"
  | "removing"
  | "disconnected"
  | "error"
  | "offline";

// Publication is one address of an app. error is what holds it up and may
// come with any status but live; releasable: releaseHostname would take it.
export type Publication = {
  hostname: string;
  app_id: string;
  server_id: string;
  status: PublicationState;
  error: string;
  conflict: DNSRecord[];
  releasable: boolean;
};

export type CloudflareConnection = {
  connected: boolean;
  state: ConnectionState;
  error: string;
  account_name: string;
  zones: CloudflareZone[];
  // When the domains were last read; null without a connection.
  zones_at: string | null;
  // Every server's published addresses.
  publications: Publication[];
  // false without ENCRYPTION_KEY.
  can_connect: boolean;
  // How the account is connected, "" without a connection.
  auth: "" | "token" | "oauth";
  // A person can connect by allowing access at Cloudflare.
  can_oauth: boolean;
};

export type PublicationsAnswer = {
  connected: boolean;
  state: ConnectionState;
  publications: Publication[];
  connector: { container: "none" | "running" | "starting" | "failed" | "unmanaged"; connections: number; error: string };
};

export type CloudflareAccount = { id: string; name: string };

// CLOUDFLARE_TOKENS_URL is where a person makes an API token.
export const CLOUDFLARE_TOKENS_URL = "https://dash.cloudflare.com/profile/api-tokens";
export const CLOUDFLARE_DASHBOARD_URL = "https://dash.cloudflare.com";
// CLOUDFLARE_PERMISSIONS are what a token needs, worded as in the API's
// refusals ("The Cloudflare API token is missing: Zone: DNS, Edit").
export const CLOUDFLARE_PERMISSIONS = ["Account: Cloudflare Tunnel, Edit", "Zone: DNS, Edit", "Zone: Zone, Read"] as const;

// CLOUDFLARE_NOTIFICATION says something changed: read again. Its server_id
// is "" for a change of the connection.
export const CLOUDFLARE_NOTIFICATION = "cloudflare";

// CLOUDFLARE_FAST_MS is how often a visible page reads again while something
// moves, CLOUDFLARE_SLOW_MS otherwise: nothing tells the page that a server
// went silent, and an event reaches only the browsers of one API replica.
export const CLOUDFLARE_FAST_MS = 5_000;
export const CLOUDFLARE_SLOW_MS = 30_000;

const api = createJsonClient(apiBase);
const base = "/api/v1/cloudflare";

const post = <T>(name: string, body?: unknown) => api.call<T>(`${base}/${name}`, body === undefined ? { method: "POST" } : jsonPost(body));

// getConnection and getPublications read the API's database, never
// Cloudflare or the server.
export function getConnection(signal?: AbortSignal): Promise<CloudflareConnection> {
  return api.call<CloudflareConnection>(`${base}/get-connection`, { signal });
}

export function getPublications(serverId: string, appId?: string, signal?: AbortSignal): Promise<PublicationsAnswer> {
  const q = new URLSearchParams({ server_id: serverId });
  if (appId) q.set("app_id", appId);
  return api.call<PublicationsAnswer>(`${base}/get-publications?${q}`, { signal });
}

// checkHostname says whether an app (none: a new one) could publish an
// address, or why not. A DNS record in the way shows only after the save.
export function checkHostname(
  serverId: string,
  hostname: string,
  appId?: string,
  signal?: AbortSignal,
): Promise<{ usable: boolean; reason: string }> {
  const q = new URLSearchParams({ server_id: serverId, hostname });
  if (appId) q.set("app_id", appId);
  return api.call(`${base}/check-hostname?${q}`, { signal });
}

// connectAccount connects the account of an API token, or answers the
// accounts to choose from (nothing is stored then: call it again with the
// token and one of them). An empty answer means it is connected.
export async function connectAccount(token: string, accountId?: string): Promise<CloudflareAccount[]> {
  const out = await post<{ accounts?: CloudflareAccount[] } | null>("connect", {
    token,
    ...(accountId ? { account_id: accountId } : {}),
  });
  return out?.accounts ?? [];
}

// startSignIn begins allowing access at Cloudflare and answers the address to
// open there. It comes back to the settings page with a grant or an error.
export async function startSignIn(): Promise<string> {
  return (await post<{ url: string }>("start-oauth")).url;
}

// connectGrant is connectAccount for the grant a sign-in came back with.
export async function connectGrant(grantId: string, accountId?: string): Promise<CloudflareAccount[]> {
  const out = await post<{ accounts?: CloudflareAccount[] } | null>("connect-oauth", {
    grant_id: grantId,
    ...(accountId ? { account_id: accountId } : {}),
  });
  return out?.accounts ?? [];
}

// returnError says what a sign-in's error code means.
export function returnError(code: string): string {
  switch (code) {
    case "denied":
      return "Access wasn't allowed at Cloudflare, so nothing was connected.";
    case "expired":
      return "This sign-in took too long, or you started it in another browser or as another user. Try again.";
    case "no_refresh":
      return "Connecting with Cloudflare isn't fully set up here: the access would end after a short time. Use an API token instead, or ask whoever runs this Winterflow to allow refresh tokens for its OAuth client.";
  }
  return "Cloudflare didn't complete the sign-in. Try again in a moment.";
}

// accessWords are the words for how the account is connected.
export function accessWords(c: Pick<CloudflareConnection, "auth"> & { can_oauth?: boolean }) {
  return c.auth === "oauth"
    ? { refused: "Cloudflare no longer accepts Winterflow's access.", renew: "Connect again", stored: "access to Cloudflare" }
    : { refused: "Cloudflare no longer accepts the token.", renew: c.can_oauth ? "Connect again" : "Replace the token", stored: "Cloudflare token" };
}

export async function refreshDomains(): Promise<void> {
  await post("refresh-domains");
}

// disconnectAccount starts the removal of everything Winterflow made at
// Cloudflare; the connection reads "disconnecting" until it is done. With
// force it only forgets the account and answers what is left there.
export async function disconnectAccount(force = false): Promise<string[]> {
  const out = await post<{ left?: string[] } | null>("disconnect", force ? { force: true } : {});
  return out?.left ?? [];
}

// cannotCleanUp: a disconnect was refused because Winterflow can't remove
// what it made, so only a forced one gets on. The API has no code for it;
// its text names the way out, and the API's own tests pin those words.
export function cannotCleanUp(e: unknown): boolean {
  return e instanceof Error && /disconnect anyway/i.test(e.message);
}

// replaceRecords agrees to replace the records in the way of an address:
// exactly those the person was shown (its conflict).
export async function replaceRecords(serverId: string, hostname: string, records: DNSRecord[]): Promise<void> {
  await post("replace-records", { server_id: serverId, hostname, records });
}

// publishHostname publishes an address the app has but nobody published.
export async function publishHostname(serverId: string, appId: string, hostname: string): Promise<void> {
  await post("publish-hostname", { server_id: serverId, app_id: appId, hostname });
}

// releaseHostname takes down an address no app uses any more.
export async function releaseHostname(hostname: string): Promise<void> {
  await post("release-hostname", { hostname });
}

// retryTunnel has a server's addresses looked at now, not at the next try.
export async function retryTunnel(serverId: string): Promise<void> {
  await post("retry", { server_id: serverId });
}

const STATUS: Record<PublicationState, StatusInfo> = {
  publishing: { tone: "warn", label: "Publishing", pulse: true },
  connecting: { tone: "warn", label: "Connecting", pulse: true },
  live: { tone: "ok", label: "Live" },
  conflict: { tone: "warn", label: "Needs your OK" },
  unclaimed: { tone: "idle", label: "Not published" },
  removing: { tone: "idle", label: "Removing", pulse: true },
  disconnected: { tone: "idle", label: "Cloudflare not connected" },
  error: { tone: "bad", label: "Error" },
  offline: { tone: "bad", label: "Server is offline" },
};

// publicationInfo is a status's tone and word.
export function publicationInfo(status: PublicationState): StatusInfo {
  return STATUS[status] ?? { tone: "idle", label: "Unknown" };
}

const MOVING = new Set<PublicationState>(["publishing", "connecting", "removing"]);

// isMoving: the answer is about to change by itself.
function isMoving(a: { state: ConnectionState; publications: Publication[] }): boolean {
  return a.state === "disconnecting" || a.publications.some((p) => MOVING.has(p.status));
}

// settled is an answer as the pages show it: while the account is being
// disconnected nothing is published, so a record in the way needs no OK.
function settled<T extends { state: ConnectionState; publications: Publication[] }>(a: T): T {
  if (a.state !== "disconnecting") return a;
  return {
    ...a,
    publications: a.publications.map((p) => (p.status === "conflict" ? { ...p, status: "disconnected", conflict: [], error: "" } : p)),
  };
}

const pageVisible = () => document.visibilityState === "visible";

type Read<T> = { answer: T | null; error: string; reload: () => Promise<void> };

// useCloudflareRead keeps an answer current: it reads on mount, on a
// cloudflare event of serverId (null: of any server), when the event stream
// is back after a drop, when the page becomes visible, and on a timer while
// it is visible; a hidden page waits until it is shown. A failed read keeps
// the last answer. key names what read reads; "" reads nothing.
function useCloudflareRead<T extends { state: ConnectionState; publications: Publication[] }>(
  key: string,
  serverId: string | null,
  read: (signal: AbortSignal) => Promise<T>,
): Read<T> {
  const { subscribe, connected } = useNotifications();
  const visible = usePageVisible();
  const [state, setState] = useState<{ key: string; answer: T | null; error: string }>({ key, answer: null, error: "" });
  const readRef = useRef(read);
  useEffect(() => {
    readRef.current = read;
  });
  const reloadRef = useRef<(() => Promise<void>) | null>(null);

  useEffect(() => {
    if (!key) return;
    let alive = true;
    const reload = oneAtATime(async () => {
      if (!alive) return;
      try {
        const answer = await withDeadline(READ_DEADLINE_MS, (signal) => readRef.current(signal));
        if (alive) setState({ key, answer: settled(answer), error: "" });
      } catch (e) {
        if (!alive) return;
        const error = e instanceof Error && e.message ? e.message : "Couldn't read what is published through Cloudflare";
        setState((s) => ({ key, answer: s.key === key ? s.answer : null, error }));
      }
    });
    reloadRef.current = reload;
    void reload();
    const unsubscribe = subscribe((n) => {
      if (n.type !== CLOUDFLARE_NOTIFICATION || !pageVisible()) return;
      const from = (n.payload as { server_id?: string } | undefined)?.server_id;
      if (serverId === null || !from || from === serverId) void reload();
    });
    const onVisible = () => {
      if (pageVisible()) void reload();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      alive = false;
      reloadRef.current = null;
      unsubscribe();
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [key, serverId, subscribe]);

  const answer = state.key === key && key ? state.answer : null;
  const every = answer && isMoving(answer) ? CLOUDFLARE_FAST_MS : CLOUDFLARE_SLOW_MS;
  useEffect(() => {
    if (!key || !visible) return;
    const timer = setInterval(() => void reloadRef.current?.(), every);
    return () => clearInterval(timer);
  }, [key, visible, every]);

  // A stream that comes back may have missed events; its first connection
  // follows the read on mount, which is enough.
  const wasConnected = useRef(connected);
  const wasUp = useRef(connected);
  useEffect(() => {
    if (connected && !wasConnected.current && wasUp.current && pageVisible()) void reloadRef.current?.();
    wasConnected.current = connected;
    if (connected) wasUp.current = true;
  }, [connected]);

  const reload = useCallback(() => reloadRef.current?.() ?? Promise.resolve(), []);
  return { answer, error: state.key === key ? state.error : "", reload };
}

export type CloudflareConnectionRead = {
  // connection: null until the first answer.
  connection: CloudflareConnection | null;
  // error is why the last read failed, "" when it didn't.
  error: string;
  // reload reads again; it resolves once that read has ended and never
  // rejects.
  reload: () => Promise<void>;
};

// useCloudflareConnection is the organization's Cloudflare account, its
// domains and every published address, kept current.
export function useCloudflareConnection(): CloudflareConnectionRead {
  const { answer, error, reload } = useCloudflareRead("connection", null, getConnection);
  return { connection: answer, error, reload };
}

export type PublicationsRead = {
  // answer: null until the first answer, and with no serverId.
  answer: PublicationsAnswer | null;
  error: string;
  reload: () => Promise<void>;
  // off: there is no one to ask (a connected server's local UI), so no
  // answer is under way either.
  off?: boolean;
};

// usePublications is what a server (or one app on it) publishes through
// Cloudflare, kept current. It reads nothing for serverId "".
export function usePublications(serverId: string, appId?: string): PublicationsRead {
  const { connected } = useInstance();
  const off = connected && serverId !== "";
  const key = serverId && !off ? `${serverId}/${appId ?? ""}` : "";
  const read = useCloudflareRead(key, serverId, (signal) => getPublications(serverId, appId, signal));
  return off ? { ...read, off } : read;
}
