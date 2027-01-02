import { createContext } from "react";

export type Server = {
  id: string;
  organizationId: string;
  name: string;
  createdAt: string;
  lastSeenAt: string | null;
  // When the server was disconnected from Winterflow on its own machine; its
  // history stays until it is removed. Null (or absent) on any other.
  disconnectedAt?: string | null;
  // Agent-reported facts (server_ip, system_cpu_cores, system_memory_total,
  // system_disk_total, version, os, arch, hostname, public_key, ...).
  capabilities: Record<string, string>;
  // Agent-reported feature flags (e.g. ingress). Absent = unknown agent
  // version; treat as unsupported.
  features?: Record<string, boolean>;
};

export type ServerLiveness = "online" | "unknown";

export type ServersContextValue = {
  servers: Server[];
  // The server addressed by the URL (null when the URL names an unknown
  // server); outside a server's scope, the last one the tab used.
  activeServer: Server | null;
  activeServerId: string | null;
  // selectServer navigates the tab into another server's scope.
  selectServer: (id: string) => void;
  // Live liveness per server id: seeded from get-servers-status, then updated
  // by server_status SSE notifications. Missing entry = unknown.
  statusByServer: Record<string, ServerLiveness>;
  loading: boolean;
  // loaded: the signed-in user's servers were read at least once (loading
  // is also false before that, while the sign-in is being checked).
  loaded: boolean;
  error: string | null;
  refresh: () => Promise<void>;
};

export const ServersContext = createContext<ServersContextValue | undefined>(
  undefined,
);
