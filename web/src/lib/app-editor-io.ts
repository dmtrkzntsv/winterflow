// Shared load/save plumbing for the app editor, used by the New app forms
// and the app page's Configuration tab: decoding an app.get payload into
// editor state, validating it (editorErrors), and building the app.save
// payload (encrypting touched secrets, passing the "<encrypted>" placeholder
// through so the agent preserves stored values).
import { declaredRow, declaredRowsOf, declaredValueError } from "@/lib/declared-variables";
import { validHostname } from "@/lib/domains";
import { ENCRYPTED, encryptSecret } from "@/lib/ecies";
import type { FieldErrors } from "@/lib/field-errors";
import type { AppDetailPayload } from "@/context/apps-context-base";
import {
  DEFAULT_COMPOSE,
  exposeTarget,
  isComposeFile,
  localId,
  TUNNEL,
  type AppEditorState,
  type AppFileMeta,
  type AppSourceConfig,
  type AppVariableMeta,
  type IngressDomain,
  type IngressRedirect,
  type PortPin,
} from "@/types/app-config";

export function emptyEditorState(): AppEditorState {
  const composeId = localId("file");
  return {
    config: {
      id: "",
      name: "",
      description: "",
      color: "#64748b",
      files: [{ id: composeId, filename: "compose.yml", is_encrypted: false }],
      variables: [],
    },
    files: { [composeId]: DEFAULT_COMPOSE },
    variables: {},
    storageVariables: [],
  };
}

// b64ToString decodes a base64 string to UTF-8 (Go encodes []byte as base64 in
// JSON). Falls back to the raw value if it isn't valid base64.
function b64ToString(b64: string): string {
  try {
    return new TextDecoder().decode(
      Uint8Array.from(atob(b64), (c) => c.charCodeAt(0)),
    );
  } catch {
    return b64;
  }
}

// stateFromDetail builds editor state from an app.get payload. Config metadata
// (which items are secret) comes from the stored config blob; content for files
// and the values for variables come from the payload arrays.
export function stateFromDetail(
  appId: string,
  d: AppDetailPayload,
): AppEditorState {
  const cfgRaw = d.app.config ? b64ToString(d.app.config) : "{}";
  let cfg: {
    name?: string;
    description?: string;
    icon?: string;
    color?: string;
    files?: { filename: string; is_encrypted?: boolean }[];
    variables?: { name: string; is_encrypted?: boolean }[];
  } = {};
  try {
    cfg = JSON.parse(cfgRaw);
  } catch {
    cfg = {};
  }

  const encFile = new Map(
    (cfg.files ?? []).map((f) => [f.filename, !!f.is_encrypted]),
  );
  const encVar = new Map(
    (cfg.variables ?? []).map((v) => [v.name, !!v.is_encrypted]),
  );

  const files: AppEditorState["files"] = {};
  const fileMetas = (d.app.files ?? []).map((f) => {
    const id = localId("file");
    const encrypted = f.encrypted ?? encFile.get(f.name) ?? false;
    // Encrypted content is masked by the agent ("<encrypted>"); keep it as the
    // placeholder so save preserves the stored secret unless re-entered.
    files[id] = encrypted ? ENCRYPTED : b64ToString(f.content);
    return encrypted ? { id, filename: f.name, is_encrypted: true, storedAs: f.name } : { id, filename: f.name, is_encrypted: false };
  });

  const variables: AppEditorState["variables"] = {};
  const varMetas = (d.app.variables ?? []).map((v) => {
    const id = localId("var");
    const encrypted = v.encrypted ?? encVar.get(v.name) ?? false;
    variables[id] = encrypted ? ENCRYPTED : b64ToString(v.content);
    return encrypted ? { id, name: v.name, is_encrypted: true, storedAs: v.name } : { id, name: v.name, is_encrypted: false };
  });

  const cfgSource = (cfg as { source?: import("@/types/app-config").AppSourceConfig }).source;

  const cfgIngress = (cfg as { ingress?: { domains?: unknown[]; redirects?: unknown[] } }).ingress;
  const ingress = cfgIngress
    ? {
        domains: (cfgIngress.domains ?? []).map((dom) => {
          const v = dom as { domain?: string; expose?: string; upstream_port?: number; ssl?: boolean; via?: string };
          return {
            id: localId("dom"),
            domain: v.domain ?? "",
            ...(v.expose ? { expose: v.expose } : {}),
            upstream_port: v.upstream_port ?? ("" as const),
            ssl: v.ssl ?? false,
            ...(v.via === TUNNEL ? { via: TUNNEL } : {}),
          };
        }),
        redirects: (cfgIngress.redirects ?? []).map((r) => {
          const v = r as { domain?: string; path?: string; to?: string; code?: number; ssl?: boolean };
          return {
            id: localId("red"),
            domain: v.domain ?? "",
            path: v.path ?? "",
            to: v.to ?? "",
            code: (v.code ?? 301) as 301 | 302 | 307 | 308,
            ssl: v.ssl ?? false,
          };
        }),
      }
    : undefined;

  return {
    config: {
      id: appId,
      name: cfg.name ?? "",
      description: cfg.description ?? "",
      icon: cfg.icon ?? "",
      color: cfg.color ?? "#64748b",
      files: fileMetas,
      variables: varMetas,
      source: cfgSource,
      ingress,
      ports: (cfg as { ports?: Record<string, PortPin> }).ports ?? {},
    },
    files,
    variables,
    storageVariables: d.storage_variables ?? [],
    declared: d.declared_variables ?? [],
    declaredRows: declaredRowsOf(d.declared_variables ?? [], varMetas),
    expose: d.expose ?? [],
  };
}

// newGitSource is the Git source a newly Git-deployed app starts with.
export function newGitSource(): AppSourceConfig {
  return { repo_url: "", branch: "main", compose_path: "", auto_update: true, poll_seconds: 120 };
}

// newAddressRow is a blank address (hostname -> port) row.
export function newAddressRow(): IngressDomain {
  return { id: localId("dom"), domain: "", upstream_port: "", ssl: true };
}

// pruneBlankAddresses drops the address and redirect rows a create form
// left untouched (its one Address row starts blank), and the ingress itself
// when nothing is left, so an app created without an address saves exactly
// as before (no ingress key). Only the create forms use it: an existing
// app's empty ingress is saved as it was loaded.
export function pruneBlankAddresses(state: AppEditorState): AppEditorState {
  const ing = state.config.ingress;
  if (!ing) return state;
  const domains = ing.domains.filter((d) => d.domain.trim() !== "" || d.upstream_port !== "" || Boolean(d.expose));
  const redirects = ing.redirects.filter((r) => r.domain.trim() !== "" || r.path.trim() !== "" || r.to.trim() !== "");
  const ingress = domains.length > 0 || redirects.length > 0 ? { domains, redirects } : undefined;
  return { ...state, config: { ...state.config, ingress } };
}

const REDIRECT_CODES = new Set([301, 302, 307, 308]);

// redirectTargetError checks a redirect's target and code. Go's net/url
// leaves Host empty for forms like "http:/foo" or "http:///foo" and
// Validate() rejects them, but WHATWG new URL() normalizes them to a
// non-empty host, so the raw value must also be scheme://non-slash, and
// may not hold whitespace (WHATWG strips embedded tab/newline; Go's
// url.Parse rejects them). The brace check mirrors
// internal/domain/model/ingress.go Validate(): Caddy expands {env.*} and
// {http.request.*} placeholders in the Location header at request time, so
// braces could leak secrets to an attacker-controlled target. The Go check
// is the security boundary; this is faster feedback.
function redirectTargetError(r: IngressRedirect): string {
  const to = r.to.trim();
  let target: URL | null = null;
  try {
    target = new URL(r.to);
  } catch {
    target = null;
  }
  if (
    !target ||
    (target.protocol !== "http:" && target.protocol !== "https:") ||
    target.host === "" ||
    !/^https?:\/\/[^/]/i.test(to) ||
    /\s/.test(to)
  )
    return "Send it to a full address starting with http:// or https://.";
  if (/[{}]/.test(r.to)) return "The target can't contain { or }.";
  if (!REDIRECT_CODES.has(r.code)) return "Pick 301, 302, 307 or 308.";
  return "";
}

// editorErrors names every problem in the editor's state by field: name,
// repo_url, branch, files, file:<id>, file:<id>:content, var:<id>,
// var:<id>:value, decl:<NAME>, domain:<id>, port:<id>, redirect-host:<id>,
// redirect-path:<id>, redirect-to:<id>. Ingress rows are
// read in the order the server's Validate reads them: addresses, then
// redirects, each claiming its hostname; a path rule needs a hostname
// claimed above it. A draft (saved, not deployed) may leave a required
// declared variable empty.
export function editorErrors(state: AppEditorState, draft = false): FieldErrors {
  const out: FieldErrors = {};
  const { config } = state;
  if (!config.name.trim()) out.name = "Give the app a name.";
  const src = config.source;
  if (src) {
    if (!src.repo_url.trim()) out.repo_url = "Enter the repository's URL.";
    if (!src.branch.trim()) out.branch = "Enter a branch.";
  }
  // A Git-deployed app may take its compose file from the repository.
  if (!src && !config.files.some((f) => isComposeFile(f.filename))) out.files = "Add a compose file named compose.yml.";
  for (const f of config.files) {
    if (!f.filename.trim()) out[`file:${f.id}`] = "Name this file.";
    const content = state.files[f.id] ?? "";
    if (renamedStoredSecret(f, f.filename, content)) out[`file:${f.id}:content`] = RENAMED_FILE;
    else if (placeholderMisuse(f, f.filename, content)) out[`file:${f.id}:content`] = PLACEHOLDER_REFUSED_FILE;
  }
  // A name used twice: the row a declared variable's form edits keeps it,
  // every other row is flagged (it would replace or be replaced by it).
  const declaredIds = new Set(Object.values(state.declaredRows ?? {}));
  const firstOf = new Map<string, string>();
  for (const v of [...config.variables].sort((a, b) => Number(declaredIds.has(b.id)) - Number(declaredIds.has(a.id)))) {
    const name = v.name.trim();
    if (name && !firstOf.has(name)) firstOf.set(name, v.id);
  }
  for (const v of config.variables) {
    if (!v.name.trim()) out[`var:${v.id}`] = "Name this variable.";
    else if (firstOf.get(v.name.trim()) !== v.id) out[`var:${v.id}`] = "Another variable has this name.";
    const value = state.variables[v.id] ?? "";
    if (renamedStoredSecret(v, v.name, value)) out[`var:${v.id}:value`] = RENAMED_VAR;
    else if (placeholderMisuse(v, v.name, value)) out[`var:${v.id}:value`] = PLACEHOLDER_REFUSED;
  }
  const pinned = new Map<number, string>();
  for (const [id, p] of livePins(state)) {
    const host = Number(p.host);
    if (p.host === "" || !Number.isInteger(host) || host < 1 || host > 65535) out[`pin:${id}`] = "Enter a port from 1 to 65535.";
    else if (pinned.has(host)) out[`pin:${id}`] = `${pinned.get(host)} is pinned to this port already.`;
    else pinned.set(host, id);
  }
  for (const d of state.declared ?? []) {
    const row = declaredRow(state, d);
    const value = row ? (state.variables[row.id] ?? "") : "";
    const message = declaredValueError(d, value, row !== undefined && holdsStoredSecret(row, row.name), draft);
    if (message) out[`decl:${d.name}`] = message;
  }

  const ing = config.ingress;
  if (!ing) return out;
  const seen = new Set<string>();
  const claim = (host: string): string => {
    if (!validHostname(host)) return host ? "Use a lowercase hostname like app.example.com." : "Enter a hostname.";
    if (seen.has(host)) return "This hostname is already used above.";
    seen.add(host);
    return "";
  };
  const webTargets = new Set((state.expose ?? []).filter((e) => e.protocol === "http").map(exposeTarget));
  for (const d of ing.domains) {
    const host = claim(d.domain);
    if (host) out[`domain:${d.id}`] = host;
    if (d.expose) {
      if (!webTargets.has(d.expose)) out[`port:${d.id}`] = "Pick one of the app's web ports.";
      continue;
    }
    const port = Number(d.upstream_port);
    if (d.upstream_port === "" || !Number.isInteger(port) || port < 1 || port > 65535)
      out[`port:${d.id}`] = "Enter a port from 1 to 65535.";
  }
  const tunnel = new Set(ing.domains.filter((d) => d.via === TUNNEL).map((d) => d.domain));
  for (const r of ing.redirects) {
    const to = redirectTargetError(r);
    if (to) out[`redirect-to:${r.id}`] = to;
    if (/[{}]/.test(r.path)) out[`redirect-path:${r.id}`] = "The path can't contain { or }.";
    else if (r.path !== "" && !r.path.startsWith("/")) out[`redirect-path:${r.id}`] = "The path must start with /.";
    // Before claim, which would call a whole-domain redirect a duplicate.
    const host = tunnel.has(r.domain)
      ? "Redirects don't work on an address reached through Cloudflare Tunnel."
      : r.path === ""
        ? claim(r.domain)
        : seen.has(r.domain)
          ? ""
          : `Add ${r.domain || "this hostname"} as an address or a whole-domain redirect above this rule first.`;
    if (host) out[`redirect-host:${r.id}`] = host;
  }
  return out;
}

// addressesChanged says whether the addresses differ from the saved ones.
export function addressesChanged(state: AppEditorState, saved: readonly IngressDomain[]): boolean {
  return JSON.stringify(state.config.ingress?.domains ?? []) !== JSON.stringify(saved);
}

// redirectsShown says whether the editor shows the app's redirects: with
// ingress, and without it when one may be in the way of a Cloudflare address
// or lost its address to an edit.
export function redirectsShown(state: AppEditorState, ingressOn: boolean, saved: readonly IngressDomain[]): boolean {
  const ing = state.config.ingress;
  if (ingressOn || !ing?.redirects.length) return ingressOn;
  return ing.domains.some((d) => d.via === TUNNEL) || addressesChanged(state, saved);
}

// shownErrors are editorErrors' problems the editor can show. Without
// ingress, or until the server is known, that leaves out the redirects and
// the ingress addresses still as saved: they are sent as they were loaded,
// and must not block Save out of sight, unless a Cloudflare address has the
// same hostname.
export function shownErrors(state: AppEditorState, ingressOn: boolean, saved: readonly IngressDomain[], draft: boolean): FieldErrors {
  const found = editorErrors(state, draft);
  if (ingressOn) return found;
  const domains = state.config.ingress?.domains ?? [];
  const asSaved = new Set(saved.map((d) => JSON.stringify(d)));
  const published = new Set(domains.filter((d) => d.via === TUNNEL).map((d) => d.domain));
  const hidden = new Set(domains.filter((d) => !published.has(d.domain) && asSaved.has(JSON.stringify(d))).map((d) => d.id));
  const redirects = redirectsShown(state, ingressOn, saved);
  return Object.fromEntries(
    Object.entries(found).filter(([k]) => {
      if (k.startsWith("redirect-")) return redirects;
      const row = /^(?:domain|port):(.*)$/.exec(k);
      return !row || !hidden.has(row[1]);
    }),
  );
}

// livePins are the pins of the app's expose entries as app.get listed
// them: a pin of an entry that is gone is neither checked nor sent (the
// server drops it too: a removed entry loses its port on the save).
function livePins(state: AppEditorState): [string, PortPin][] {
  const live = new Set((state.expose ?? []).map((e) => e.id));
  return Object.entries(state.config.ports ?? {}).filter(([id, p]) => p.pinned && live.has(id));
}

type SecretItem = { is_encrypted: boolean; storedAs?: string };

// holdsStoredSecret says whether a secret row still stands for the secret
// the agent holds: it is secret and keeps the name it was read under (the
// agent keys a kept secret by name, so a renamed one keeps nothing).
export function holdsStoredSecret(item: SecretItem, name: string): boolean {
  return item.is_encrypted && item.storedAs !== undefined && item.storedAs === name.trim();
}

// keepsStored says whether a secret's value stands for the one the
// agent already holds (sent as the placeholder, which keeps it): untouched,
// or left empty after Replace.
function keepsStored(item: SecretItem, name: string, value: string): boolean {
  return holdsStoredSecret(item, name) && (value === ENCRYPTED || value === "");
}

// placeholderMisuse is a value that starts with the placeholder without
// standing for a stored secret: sent, it would keep (or become) the wrong
// value.
function placeholderMisuse(item: SecretItem, name: string, value: string): boolean {
  return value.startsWith(ENCRYPTED) && !keepsStored(item, name, value);
}

// renamedStoredSecret is a stored secret renamed without a new value: the
// agent keeps nothing under the new name, so it needs one.
function renamedStoredSecret(item: SecretItem, name: string, value: string): boolean {
  return item.is_encrypted && item.storedAs !== undefined && !holdsStoredSecret(item, name) && (value === "" || value === ENCRYPTED);
}

const PLACEHOLDER_REFUSED = `A value can't start with ${ENCRYPTED}.`;
const PLACEHOLDER_REFUSED_FILE = `A file can't start with ${ENCRYPTED}.`;
const RENAMED_VAR = "Enter a value: a renamed secret doesn't keep its old one.";
const RENAMED_FILE = "Paste the contents again: a renamed secret file doesn't keep its old contents.";

// mapItem sends a kept stored secret as the "<encrypted>" placeholder (the
// agent keeps what it holds), encrypts any other secret value or file, and
// sends plaintext as-is.
async function mapItem(name: string, rawContent: string, encrypted: boolean, kept: boolean, publicKey: string) {
  let content = rawContent;
  if (kept) content = ENCRYPTED;
  else if (encrypted) content = await encryptSecret(rawContent, publicKey);
  return { name: name.trim(), encrypted, content };
}

// buildSavePayload assembles the app.save request body from editor state.
// getPublicKey is only invoked when a secret actually needs encrypting.
export async function buildSavePayload(
  state: AppEditorState,
  getPublicKey: () => Promise<string>,
  appId?: string,
) {
  // The placeholder is only ever sent for a secret the agent holds under
  // that name: anywhere else it would be kept as text or drop the item.
  for (const f of state.config.files) {
    const content = state.files[f.id] ?? "";
    if (renamedStoredSecret(f, f.filename, content)) throw new Error(`${f.filename.trim() || "A file"}: ${RENAMED_FILE}`);
    if (placeholderMisuse(f, f.filename, content)) throw new Error(`${f.filename.trim() || "A file"}: ${PLACEHOLDER_REFUSED_FILE}`);
  }
  for (const v of state.config.variables) {
    const value = state.variables[v.id] ?? "";
    if (renamedStoredSecret(v, v.name, value)) throw new Error(`${v.name.trim() || "A variable"}: ${RENAMED_VAR}`);
    if (placeholderMisuse(v, v.name, value)) throw new Error(`${v.name.trim() || "A variable"}: ${PLACEHOLDER_REFUSED}`);
  }
  // A declared variable left empty is not sent: the compose file's own
  // value stands.
  const declaredIds = new Set((state.declared ?? []).map((d) => declaredRow(state, d)?.id));
  const sentVariables = state.config.variables.filter(
    (v) => !(declaredIds.has(v.id) && (state.variables[v.id] ?? "") === "" && !holdsStoredSecret(v, v.name)),
  );
  const fileKept = (f: AppFileMeta) => keepsStored(f, f.filename, state.files[f.id] ?? "");
  const varKept = (v: AppVariableMeta) => keepsStored(v, v.name, state.variables[v.id] ?? "");
  const needsKey =
    state.config.files.some((f) => f.is_encrypted && !fileKept(f)) ||
    sentVariables.some((v) => v.is_encrypted && !varKept(v));
  const publicKey = needsKey ? await getPublicKey() : "";

  const files = await Promise.all(
    state.config.files.map((f) => mapItem(f.filename, state.files[f.id] ?? "", f.is_encrypted, fileKept(f), publicKey)),
  );
  const variables = await Promise.all(
    sentVariables.map((v) => mapItem(v.name, state.variables[v.id] ?? "", v.is_encrypted, varKept(v), publicKey)),
  );

  const config = {
    name: state.config.name.trim(),
    description: state.config.description || "",
    icon: state.config.icon || "",
    color: state.config.color || "",
    files: state.config.files.map((f) => ({
      filename: f.filename.trim(),
      is_encrypted: f.is_encrypted,
    })),
    variables: sentVariables.map((v) => ({
      name: v.name.trim(),
      is_encrypted: v.is_encrypted,
    })),
    // Only the pins: the agent keeps every other port, and a save without
    // an entry unpins it.
    ports: Object.fromEntries(livePins(state).map(([id, p]) => [id, { host: Number(p.host), pinned: true }])),
    ...(state.config.ingress
      ? {
          ingress: {
            domains: state.config.ingress.domains.map((d) => ({
              domain: d.domain.trim(),
              ...(d.expose ? { expose: d.expose } : { upstream_port: Number(d.upstream_port) }),
              ssl: d.ssl,
              ...(d.via === TUNNEL ? { via: d.via } : {}),
            })),
            redirects: state.config.ingress.redirects.map((r) => ({
              domain: r.domain.trim(),
              ...(r.path ? { path: r.path.trim() } : {}),
              to: r.to.trim(),
              code: r.code,
              ...(r.path ? {} : { ssl: r.ssl }),
            })),
          },
        }
      : {}),
  };

  const app: Record<string, unknown> = {
    name: state.config.name.trim(),
    icon: state.config.icon || "",
    color: state.config.color || "",
  };
  if (appId) app.id = appId;

  // Git source: token is encrypted like any secret; unchanged tokens ride as
  // the placeholder so the agent keeps the stored ciphertext.
  let source: Record<string, unknown> | undefined;
  const src = state.config.source;
  if (src) {
    let token = "";
    if (state.sourceToken) {
      token = await encryptSecret(state.sourceToken, await getPublicKey());
    } else if (src.token_set) {
      token = ENCRYPTED;
    }
    source = {
      repo_url: src.repo_url.trim(),
      branch: src.branch.trim(),
      compose_path: (src.compose_path || "").trim(),
      auto_update: src.auto_update,
      poll_seconds: src.poll_seconds || 0,
      token,
    };
    // The committed config blob carries the source metadata (never the token)
    // so the editor can redisplay it.
    (config as Record<string, unknown>).source = {
      repo_url: source.repo_url,
      branch: source.branch,
      compose_path: source.compose_path,
      auto_update: source.auto_update,
      poll_seconds: source.poll_seconds,
      token_set: Boolean(state.sourceToken) || Boolean(src.token_set),
    };
  }

  return source ? { app, config, files, variables, source } : { app, config, files, variables };
}
