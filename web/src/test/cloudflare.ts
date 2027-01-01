import type { CloudflareConnection, DNSRecord, Publication, PublicationsAnswer } from "@/lib/cloudflare";

// Cloudflare answers for tests: made-up names only.
export const publication = (over: Partial<Publication> = {}): Publication => ({
  hostname: "blog.example.com",
  app_id: "a1",
  server_id: "s1",
  status: "live",
  error: "",
  conflict: [],
  releasable: false,
  ...over,
});

export const dnsRecord = (over: Partial<DNSRecord> = {}): DNSRecord => ({
  id: "r1",
  type: "A",
  name: "blog.example.com",
  content: "203.0.113.7",
  comment: "",
  proxied: false,
  modified_on: "2026-01-01T00:00:05Z",
  ...over,
});

export const connection = (over: Partial<CloudflareConnection> = {}): CloudflareConnection => ({
  connected: true,
  state: "active",
  error: "",
  account_name: "Example Account",
  zones: [
    { id: "z1", name: "example.com", status: "active" },
    { id: "z2", name: "example.org", status: "active" },
  ],
  zones_at: "2026-12-24T07:54:02Z",
  publications: [publication()],
  can_connect: true,
  auth: "token",
  can_oauth: false,
  ...over,
});

export const notConnected = (over: Partial<CloudflareConnection> = {}): CloudflareConnection =>
  connection({ connected: false, state: "", auth: "", account_name: "", zones: [], zones_at: null, publications: [], ...over });

export const publications = (over: Partial<PublicationsAnswer> = {}): PublicationsAnswer => ({
  connected: true,
  state: "active",
  publications: [publication()],
  connector: { container: "running", connections: 4, error: "" },
  ...over,
});
