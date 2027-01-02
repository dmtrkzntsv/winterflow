import type { ReactNode } from "react";

import { CloudflareAddressesContext, NO_CLOUDFLARE, type CloudflareAddressesValue } from "@/context/cloudflare-addresses";
import { useCloudflareAccount } from "@/hooks/use-cloudflare-account";
import { usePublications } from "@/lib/cloudflare";
import { useInstance } from "@/lib/instance";
import { TUNNEL } from "@/types/app-config";

type Props = Pick<CloudflareAddressesValue, "serverId" | "appId" | "feature" | "ingressOn" | "saved" | "drafts"> & { children: ReactNode };

function Reads({ children, ...known }: Props) {
  const account = useCloudflareAccount();
  const published = known.saved.some((d) => d.via === TUNNEL);
  // Polls while the page is visible: only for an app that publishes.
  const publications = usePublications(published ? known.serverId : "", known.appId);
  return (
    <CloudflareAddressesContext.Provider value={{ ...known, ...account, publications: published ? publications : null }}>
      {children}
    </CloudflareAddressesContext.Provider>
  );
}

// CloudflareAddresses reads, for the address rows inside it, the account and
// what the app publishes. On a server without the feature it asks nothing,
// unless a saved address goes through Cloudflare all the same. A connected
// server asks nothing and offers no tunnel: the cloud publishes.
export function CloudflareAddresses(props: Props) {
  const { connected } = useInstance();
  const { children, ...given } = props;
  const known = connected ? { ...given, feature: false } : given;
  if (!connected && known.serverId && (known.feature || known.saved.some((d) => d.via === TUNNEL))) return <Reads {...props} />;
  return <CloudflareAddressesContext.Provider value={{ ...known, ...NO_CLOUDFLARE }}>{children}</CloudflareAddressesContext.Provider>;
}
