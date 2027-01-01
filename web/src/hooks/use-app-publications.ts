import { useEffect, useRef } from "react";

import type { App } from "@/context/apps-context-base";
import { usePublications, type PublicationsRead } from "@/lib/cloudflare";
import { TUNNEL } from "@/types/app-config";

const tunnelHosts = (app: Pick<App, "domains"> | undefined) => (app?.domains ?? []).filter((d) => d.via === TUNNEL).map((d) => d.domain);

// useAppPublications is the app page's one read of where the app's Cloudflare
// addresses stand; an app without one asks nothing. onGone runs when an
// address the app still lists is no longer reported: it was removed
// elsewhere, so the app is to be read again.
export function useAppPublications(app: App | undefined, onGone?: () => void): PublicationsRead {
  const hosts = tunnelHosts(app);
  const id = app?.id ?? "";
  const read = usePublications(app && hosts.length > 0 ? app.serverId : "", id);
  const { answer } = read;
  const seen = useRef<{ id: string; hosts: string[] }>({ id: "", hosts: [] });
  const latest = useRef({ hosts, onGone });
  useEffect(() => {
    latest.current = { hosts, onGone };
  });
  useEffect(() => {
    if (!answer) return;
    const now = answer.publications.map((p) => p.hostname);
    const before = seen.current.id === id ? seen.current.hosts : [];
    seen.current = { id, hosts: now };
    if (before.some((h) => !now.includes(h) && latest.current.hosts.includes(h))) latest.current.onGone?.();
  }, [answer, id]);
  return read;
}
