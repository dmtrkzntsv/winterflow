import { CloudflareSettingsLink } from "@/components/cloudflare/settings-link";
import { useCloudflareAddresses } from "@/context/cloudflare-addresses";

// AccountUnread says that the account's domains could not be read.
export function AccountUnread() {
  const { reload } = useCloudflareAddresses();
  return (
    <span>
      Couldn't read the Cloudflare domains.{" "}
      <button type="button" className="inline-flex items-center underline underline-offset-4 max-sm:min-h-10" onClick={() => void reload()}>
        Try again
      </button>
    </span>
  );
}

// PublishOffer stands where a form has no address fields: without an account
// it points to connecting one (lead begins its sentence), and it says when
// the account could not be read. Nothing on a server that can't publish.
export function PublishOffer({ lead }: { lead: string }) {
  const { feature, connection, error } = useCloudflareAddresses();
  if (!feature) return null;
  if (!connection) return error ? <AccountUnread /> : null;
  if (connection.connected) return null;
  return (
    <span>
      {lead} <CloudflareSettingsLink inline>publish it through Cloudflare</CloudflareSettingsLink>.
    </span>
  );
}

// PortOnly is all a form says about addresses without ingress and without a
// connected account.
export function PortOnly() {
  const { feature, connection, error } = useCloudflareAddresses();
  // Not known yet: nothing, rather than a line that goes again.
  if (feature && !connection && !error) return null;
  return (
    <p className="text-sm text-muted-foreground">
      People reach the app on the port its compose file publishes. <PublishOffer lead="You can also" />
    </p>
  );
}
