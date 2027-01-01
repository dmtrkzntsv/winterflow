import type { CloudflareZone } from "@/lib/cloudflare";

// A hostname published through Cloudflare is a connected domain or one name
// below it. These read and write it as those two parts.

export type TunnelHostname = { name: string; zone: string };

// isUnder says whether hostname is the domain zone or below it.
export function isUnder(hostname: string, zone: string): boolean {
  return hostname === zone || hostname.endsWith(`.${zone}`);
}

// nameUnder is the part of hostname before zone ("" for the domain itself).
export function nameUnder(hostname: string, zone: string): string {
  return hostname === zone ? "" : hostname.slice(0, -zone.length - 1);
}

// splitHostname finds the closest active domain hostname is on (as the API's
// model.ZoneFor), null when none is listed. A name of several levels is kept
// whole: the API says why it can't be published.
export function splitHostname(hostname: string, zones: readonly CloudflareZone[]): TunnelHostname | null {
  let zone = "";
  for (const z of zones) if (z.status === "active" && z.name.length > zone.length && isUnder(hostname, z.name)) zone = z.name;
  return zone ? { name: nameUnder(hostname, zone), zone } : null;
}

// joinHostname is the reverse: an empty name is the domain itself.
export function joinHostname(name: string, zone: string): string {
  return name ? `${name}.${zone}` : zone;
}
