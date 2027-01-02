import { useContext, useEffect, useMemo, useRef, useState } from "react";

import { NotificationsContext, type NotificationsContextValue } from "@/context/notifications-context-base";
import { ServersContext, type Server } from "@/context/servers-context-base";
import { deleteRecoveryKey, FEATURE_RECOVERY_KEYS, keysOfMember, readRecoveryKeys, type RecoveryKey } from "@/lib/recovery-keys";

// The dialog waits for the slowest server, so a silent one is given up on
// sooner than other commands.
const READ_MS = 15_000;
const DELETE_MS = 30_000;

type Maker = { id: string; email: string };

// MemberKey is a recovery key on one connected server. sure: the member
// made it; otherwise it may be theirs (see keysOfMember).
export type MemberKey = { server: Server; key: RecoveryKey; sure: boolean };

type Found = { keys: MemberKey[]; unread: string[] };

const NONE: Found = { keys: [], unread: [] };

// useMemberKeys finds the recovery keys a member about to be removed made
// on the connected servers, and deletes the chosen ones. It reads once per
// opening: member is the one asked about, null while nobody is.
export function useMemberKeys(member: Maker | null, members: Maker[]) {
  const servers = useContext(ServersContext);
  const waitFor = useContext(NotificationsContext)?.waitFor;
  const [found, setFound] = useState<Found | null>(null);
  // The connected servers and the members as they were when the dialog
  // opened; kept while it closes, so its text stays until it is gone.
  const [opening, setOpening] = useState<{ members: Maker[]; online: Server[]; offline: string[] }>({ members: [], online: [], offline: [] });
  const [asking, setAsking] = useState<Maker | null>(null);
  const reading = useRef<Promise<Found>>(Promise.resolve(NONE));
  if (member !== asking) {
    setAsking(member);
    if (member) {
      const connected = (servers?.servers ?? []).filter((s) => s.features?.[FEATURE_RECOVERY_KEYS]);
      const isOnline = (s: Server) => servers?.statusByServer[s.id] === "online";
      setFound(null);
      setOpening({
        members,
        online: connected.filter(isOnline),
        offline: connected.filter((s) => !isOnline(s)).map((s) => s.name),
      });
    }
  }

  useEffect(() => {
    if (!asking || !waitFor) return;
    let current = true;
    const read = find(opening.online, waitFor, asking, opening.members);
    reading.current = read;
    void read.then((f) => {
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
      // settled is what the reads found, once they all ended.
      settled: () => reading.current,
      // remove deletes keys and returns what went wrong, one text per key.
      remove: async (keys: MemberKey[]): Promise<string[]> => {
        if (!waitFor) return [];
        const bounded: NotificationsContextValue["waitFor"] = (ref) => waitFor(ref, DELETE_MS);
        const results = await Promise.all(
          keys.map(({ server, key }) =>
            deleteRecoveryKey(bounded, server.id, key.id).then(
              () => null,
              (e: unknown) => server.name + ": " + (e instanceof Error ? e.message : "The key couldn't be deleted."),
            ),
          ),
        );
        return [...new Set(results.filter((r) => r !== null))];
      },
    }),
    [found, opening, waitFor],
  );
}

async function find(servers: Server[], waitFor: NotificationsContextValue["waitFor"], member: Maker, members: Maker[]): Promise<Found> {
  const reads = await Promise.all(
    servers.map(async (server) => {
      try {
        const { keys } = await readRecoveryKeys((ref) => waitFor(ref, READ_MS), server.id);
        return { server, ...keysOfMember(keys, member, members) };
      } catch {
        return { server, sure: null, unsure: null };
      }
    }),
  );
  return {
    keys: reads.flatMap(({ server, sure, unsure }) => [
      ...(sure ?? []).map((key) => ({ server, key, sure: true })),
      ...(unsure ?? []).map((key) => ({ server, key, sure: false })),
    ]),
    unread: reads.filter((r) => r.sure === null).map((r) => r.server.name),
  };
}
