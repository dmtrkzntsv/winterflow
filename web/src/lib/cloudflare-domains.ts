import type { CloudflareConnection, CloudflareZone } from "@/lib/cloudflare";
import { isUnder } from "@/lib/tunnel-hostname";

// CloudflareDomain is a domain of the connected account as one server's
// Domains page lists it, with the server's apps published on it.
export type CloudflareDomain = { name: string; active: boolean; apps: string[] };

// closest is the longest of the domains hostname is on.
function closest(hostname: string, zones: readonly CloudflareZone[]): string {
  let name = "";
  for (const z of zones) if (z.name.length > name.length && isUnder(hostname, z.name)) name = z.name;
  return name;
}

// serverCloudflareDomains are the account's domains for a server that can
// publish on them (tunnel: its agent can run one) or already does; none
// otherwise, nor while the account is being disconnected.
export function serverCloudflareDomains(c: CloudflareConnection | null, serverId: string | null, tunnel: boolean): CloudflareDomain[] {
  if (!c?.connected || c.state === "disconnecting" || !serverId) return [];
  // An address on its way out, or left without its app, uses nothing.
  const used = c.publications.filter((p) => p.server_id === serverId && !p.releasable && p.status !== "removing");
  if (!tunnel && used.length === 0) return [];
  return c.zones
    .map((z) => ({
      name: z.name,
      active: z.status === "active",
      apps: [...new Set(used.filter((p) => closest(p.hostname, c.zones) === z.name).map((p) => p.app_id))],
    }))
    .sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
}
