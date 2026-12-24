import { createContext, useContext } from "react";

import type { CloudflareConnection, PublicationsRead } from "@/lib/cloudflare";
import { TUNNEL, type AddressVia, type IngressDomain } from "@/types/app-config";

// CloudflareAddressesValue is what an app form's address rows know about
// publishing through Cloudflare. It is read once for all of them.
export type CloudflareAddressesValue = {
  serverId: string;
  appId?: string;
  // feature: the server's agent can run a tunnel.
  feature: boolean;
  ingressOn: boolean;
  // saved are the app's addresses as last saved.
  saved: readonly IngressDomain[];
  // drafts: the form can save a draft, whose addresses are published too.
  drafts?: boolean;
  // connection: null until read, and where nothing asks for it.
  connection: CloudflareConnection | null;
  error: string;
  reload: () => Promise<void>;
  // publications: null unless a saved address goes through Cloudflare.
  publications: PublicationsRead | null;
};

export const NO_CLOUDFLARE = {
  connection: null,
  error: "",
  reload: () => Promise.resolve(),
  publications: null,
} satisfies Partial<CloudflareAddressesValue>;

export const CloudflareAddressesContext = createContext<CloudflareAddressesValue>({
  serverId: "",
  feature: false,
  ingressOn: true,
  saved: [],
  ...NO_CLOUDFLARE,
});

export function useCloudflareAddresses(): CloudflareAddressesValue {
  return useContext(CloudflareAddressesContext);
}

// offersTunnel says whether "Reached through" is asked of a row: once an
// account is connected, and before that only of a row not saved yet, so an
// app's stored addresses read as they always did.
export function offersTunnel(cf: CloudflareAddressesValue, via: AddressVia, isSaved: boolean): boolean {
  return via === TUNNEL || (cf.feature && (Boolean(cf.connection?.connected) || !isSaved));
}

// defaultVia is how a new address is reached: through Cloudflare when an
// account is connected and the server's ingress is off.
export function defaultVia(cf: CloudflareAddressesValue): AddressVia {
  return cf.feature && !cf.ingressOn && cf.connection?.state === "active" ? TUNNEL : "";
}
