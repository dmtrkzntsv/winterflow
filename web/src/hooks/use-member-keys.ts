import { useContext, useEffect, useMemo, useRef, useState } from "react";

import { NotificationsContext, type NotificationsContextValue } from "@/context/notifications-context-base";
import { ServersContext, type Server, type ServersContextValue } from "@/context/servers-context-base";
import { deleteRecoveryKey, FEATURE_RECOVERY_KEYS, keysOfMember, readRecoveryKeys, type RecoveryKey } from "@/lib/recovery-keys";

// The dialog waits for the slowest server, so a silent one is given up on
// sooner than other commands.
const READ_MS = 15_000;
const DELETE_MS = 30_000;
// Somebody signed in to a server with a key can make another one until that
// key is deleted, so one look is not enough; more than this is not waited for.
const ROUNDS = 3;

type WaitFor = NotificationsContextValue["waitFor"];

// MemberKey is a member's recovery key on one connected server.
type MemberKey = { server: Server; key: RecoveryKey };
type Found = { keys: MemberKey[]; unread: string[] };

// KeysLeft is what couldn't be asked or deleted: the servers, and why.
export type KeysLeft = { servers: string[]; reasons: string[] };

// connectedServers are the servers with recovery keys, by whether they can
// be asked now.
function connectedServers(servers: ServersContextValue | undefined | null): { online: Server[]; offline: string[] } {
  const all = (servers?.servers ?? []).filter((s) => s.features?.[FEATURE_RECOVERY_KEYS] && !s.disconnectedAt);
  const isOnline = (s: Server) => servers?.statusByServer[s.id] === "online";
  return { online: all.filter(isOnline), offline: all.filter((s) => !isOnline(s)).map((s) => s.name) };
}

// useMemberKeys finds the recovery keys a member about to be removed has on
// the connected servers, and deletes them once the member is gone. It reads
// once per opening: memberId is the one asked about, null while nobody is.
export function useMemberKeys(memberId: string | null) {
  const servers = useContext(ServersContext);
  const waitFor = useContext(NotificationsContext)?.waitFor;
  const [found, setFound] = useState<Found | null>(null);
  // The connected servers as they were when the dialog opened; kept while it
  // closes, so its text stays until it is gone.
  const [opening, setOpening] = useState<ReturnType<typeof connectedServers>>({ online: [], offline: [] });
  const [asking, setAsking] = useState<string | null>(null);
  // The deletion asks the servers that are online by then.
  const latest = useRef(servers);
  useEffect(() => {
    latest.current = servers;
  }, [servers]);
  if (memberId !== asking) {
    setAsking(memberId);
    if (memberId) {
      setFound(null);
      setOpening(connectedServers(servers));
    }
  }

  useEffect(() => {
    if (!asking || !waitFor) return;
    let current = true;
    void find(opening.online, waitFor, asking).then((f) => {
      if (current) setFound(f);
    });
    return () => {
      current = false;
    };
  }, [asking, opening, waitFor]);

  return useMemo(
    () => ({
      // found is null while the servers are still being asked.
      found,
      asked: opening.online.length,
      offline: opening.offline,
      // removeAll reads the member's keys again and deletes them. Call it
      // once they can make no more in the cloud.
      removeAll: async (id: string): Promise<KeysLeft> => {
        let left: KeysLeft = { servers: [], reasons: [] };
        if (!waitFor) return left;
        for (let round = 0; round < ROUNDS; round++) {
          const { online, offline } = connectedServers(latest.current);
          const { keys, unread } = await find(online, waitFor, id);
          const results = await Promise.all(keys.map((k) => remove(k, waitFor)));
          const failed = results.filter((f) => f !== null);
          const deletedOn = [...new Set(keys.filter((_, i) => results[i] === null).map((k) => k.server.name))];
          // The last look still found some, so there may be more by now.
          const more = round === ROUNDS - 1 ? deletedOn : [];
          left = {
            servers: [...new Set([...offline, ...unread, ...failed.map((f) => f.server), ...more])],
            reasons: [
              ...offline.map((name) => `${name} is offline.`),
              ...unread.map((name) => `The recovery keys on ${name} couldn't be read.`),
              ...new Set(failed.map((f) => `${f.server}: ${f.reason}`)),
              ...more.map((name) => `New recovery keys were still being made on ${name}.`),
            ],
          };
          if (deletedOn.length === 0) break;
        }
        return left;
      },
    }),
    [found, opening, waitFor],
  );
}

// remove deletes one key; null when it is gone.
async function remove({ server, key }: MemberKey, waitFor: WaitFor): Promise<{ server: string; reason: string } | null> {
  try {
    await deleteRecoveryKey((ref) => waitFor(ref, DELETE_MS), server.id, key.id);
    return null;
  } catch (e) {
    return { server: server.name, reason: e instanceof Error ? e.message : "The key couldn't be deleted." };
  }
}

async function find(servers: Server[], waitFor: WaitFor, memberId: string): Promise<Found> {
  const reads = await Promise.all(
    servers.map(async (server) => {
      try {
        const { keys } = await readRecoveryKeys((ref) => waitFor(ref, READ_MS), server.id);
        return { server, keys: keysOfMember(keys, memberId) };
      } catch {
        return { server, keys: null };
      }
    }),
  );
  return {
    keys: reads.flatMap(({ server, keys }) => (keys ?? []).map((key) => ({ server, key }))),
    unread: reads.filter((r) => r.keys === null).map((r) => r.server.name),
  };
}
