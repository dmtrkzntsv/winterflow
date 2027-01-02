import { apiBase } from "@/config";
import type { NotificationsContextValue } from "@/context/notifications-context-base";
import { ApiError, apiFetch, jsonPost, readApiError } from "@/lib/api";
import { AgentFailure, DELIVERY_FAILED } from "@/lib/app-commands";

type WaitFor = NotificationsContextValue["waitFor"];

// RecoveryKey is a key as its server lists it, never the key itself.
// used_at with still_opens: the last key, which goes on working until
// there is another one.
export type RecoveryKey = {
  id: string;
  label: string;
  // made_by: an account's email or id, or "cli" (made on the server).
  made_by: string;
  created_at: string;
  used_at: string | null;
  still_opens: boolean;
};

// LocalConsole is the server's local UI, which the keys open: enabled is
// false when it is turned off (WEB_PORT=0). fingerprint is its
// certificate's SHA-256, empty without one.
export type LocalConsole = { enabled: boolean; urls: string[]; fingerprint: string };

export type RecoveryKeyList = { keys: RecoveryKey[]; console: LocalConsole };

// FEATURE is reported by the agent of a server connected to the cloud.
export const FEATURE_RECOVERY_KEYS = "recovery_keys";

export const MAX_LABEL_BYTES = 100;
const KEY_BYTES = 15; // 120 random bits: 24 characters of 5
// Crockford's base32: no I, L, O or U.
const ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";
const NO_SUCH_KEY = "This server has no recovery key with this id.";

// canGenerateKeys: a page open over plain HTTP has no Web Crypto digest.
export function canGenerateKeys(): boolean {
  return typeof globalThis.crypto?.subtle?.digest === "function";
}

// hashRecoveryKey is the SHA-256, in hex, of a key in its canonical form
// (upper case, with dashes): what the server keeps of it.
export async function hashRecoveryKey(canonical: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(canonical));
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

// generateRecoveryKey makes a key in the browser. shown must never be
// stored, logged, put in a URL or sent; only hash is.
export async function generateRecoveryKey(): Promise<{ shown: string; hash: string }> {
  const bytes = crypto.getRandomValues(new Uint8Array(KEY_BYTES));
  let bits = 0;
  let held = 0;
  let chars = "";
  // 32 characters are exactly 5 bits each, so none is likelier than another.
  for (const byte of bytes) {
    bits = (bits << 8) | byte;
    held += 8;
    while (held >= 5) {
      held -= 5;
      chars += ALPHABET[(bits >> held) & 31];
    }
    bits &= (1 << held) - 1;
  }
  const shown = `WFR-${chars.match(/.{4}/g)!.join("-")}`;
  return { shown, hash: await hashRecoveryKey(shown) };
}

// dispatch sends a command and waits for the agent's answer. A refusal by
// the API is an ApiError, one by the agent an AgentFailure.
async function dispatch<T>(waitFor: WaitFor, path: string, init?: RequestInit): Promise<T> {
  const res = await apiFetch(`${apiBase}/api/v1/server/${path}`, init);
  if (!res.ok) throw new ApiError((await readApiError(res)).message, res.status);
  const ref = ((await res.json()) as { data?: { request_id?: string } }).data?.request_id;
  if (!ref) throw new Error("No request id");
  const result = await waitFor(ref);
  if (result.status && result.status !== 0) throw new AgentFailure(result.error || "The server did not accept this.");
  return result.payload as T;
}

export async function readRecoveryKeys(waitFor: WaitFor, serverId: string): Promise<RecoveryKeyList> {
  const list = await dispatch<Partial<RecoveryKeyList> | undefined>(
    waitFor,
    `get-recovery-keys?server_id=${encodeURIComponent(serverId)}`,
  );
  return {
    keys: list?.keys ?? [],
    console: { enabled: list?.console?.enabled ?? false, urls: list?.console?.urls ?? [], fingerprint: list?.console?.fingerprint ?? "" },
  };
}

export type NewKey = { id: string; label: string; hash: string };

export async function createRecoveryKey(waitFor: WaitFor, serverId: string, key: NewKey): Promise<void> {
  await dispatch(waitFor, "create-recovery-key", jsonPost({ server_id: serverId, ...key }));
}

// createRefused tells a create that surely added nothing from one whose
// outcome is unknown, which may be sent again with the same id and hash.
// An answered create must never be: it could bring a deleted key back.
export function createRefused(e: unknown): boolean {
  if (e instanceof ApiError) return e.status < 500;
  return e instanceof AgentFailure && e.message !== DELIVERY_FAILED;
}

// deleteRecoveryKey deletes a key; one that is already gone is deleted (a
// repeated delete after an answer that was lost).
export async function deleteRecoveryKey(waitFor: WaitFor, serverId: string, id: string): Promise<void> {
  try {
    await dispatch(waitFor, "delete-recovery-key", jsonPost({ server_id: serverId, id }));
  } catch (e) {
    if (!(e instanceof AgentFailure && e.message === NO_SUCH_KEY)) throw e;
  }
}

// labelProblem is why the server would refuse a label, or null.
export function labelProblem(label: string): string | null {
  return new TextEncoder().encode(label.trim()).length > MAX_LABEL_BYTES
    ? `A label can have at most ${MAX_LABEL_BYTES} bytes.`
    : null;
}

// keyFile is the downloaded text: the key and what is needed to use it.
export function keyFile(shown: string, serverName: string, console: LocalConsole): string {
  return [
    `Winterflow recovery key for ${serverName}`,
    "",
    shown,
    "",
    ...(console.urls.length > 0 ? ["Open one of these addresses and sign in with the key:", ...console.urls, ""] : []),
    ...(console.fingerprint ? ["SHA-256 fingerprint of the server's certificate:", console.fingerprint, ""] : []),
    "The key signs in once.",
    "",
  ].join("\n");
}

type Maker = { id: string; email: string };

// keysOfMember finds the keys a member made on a server. A member who signs
// in through a provider has no address in the member list, while their keys
// may carry one: for them unsure holds the keys no listed member made.
export function keysOfMember(keys: RecoveryKey[], member: Maker, members: Maker[]): { sure: RecoveryKey[]; unsure: RecoveryKey[] } {
  const madeBy = (key: RecoveryKey, m: Maker) => {
    const maker = key.made_by.toLowerCase();
    return maker === m.id.toLowerCase() || (m.email !== "" && maker === m.email.toLowerCase());
  };
  const sure = keys.filter((k) => madeBy(k, member));
  const unsure = member.email
    ? []
    : keys.filter((k) => k.made_by !== "cli" && !members.some((m) => madeBy(k, m)) && !sure.includes(k));
  return { sure, unsure };
}
