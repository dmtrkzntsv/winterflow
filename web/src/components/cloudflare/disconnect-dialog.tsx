import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { disconnectAccount, type CloudflareConnection, type PublicationState } from "@/lib/cloudflare";

// UNAFFECTED: these don't lead to the server now, so nothing goes offline.
const UNAFFECTED = new Set<PublicationState>(["conflict", "unclaimed", "removing", "disconnected"]);

// DisconnectDialog asks before the account is disconnected, naming the
// addresses that go offline. With a token Cloudflare refused, Winterflow
// can't remove anything there: the person may disconnect anyway. connection
// is the one shown when the dialog was opened (null: never opened).
export function DisconnectDialog({
  connection,
  open,
  onOpenChange,
  onDisconnected,
  onCloseAutoFocus,
}: {
  connection: CloudflareConnection | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  // onDisconnected gets what is left at Cloudflare to remove by hand; the
  // dialog closes once it resolves.
  onDisconnected: (left: string[]) => Promise<void>;
  onCloseAutoFocus?: (event: Event) => void;
}) {
  const refused = connection?.state === "unauthorized";
  const hostnames = (connection?.publications ?? []).filter((p) => !UNAFFECTED.has(p.status)).map((p) => p.hostname);

  const disconnect = async () => {
    let left: string[];
    try {
      left = await disconnectAccount(refused);
    } catch (e) {
      toast.error("Couldn't disconnect", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
    await onDisconnected(left);
  };

  return (
    <ConfirmDialog
      open={open}
      onOpenChange={onOpenChange}
      title="Disconnect Cloudflare?"
      description={
        refused
          ? "Cloudflare no longer accepts the token, so Winterflow can't remove the tunnels and DNS records it made there. To have them removed, replace the token first. If you disconnect anyway, you get a list of what to remove by hand."
          : "Winterflow removes the tunnels and DNS records it made at Cloudflare, then forgets the account. Your apps keep their addresses and are published again once you connect an account."
      }
      confirmLabel={refused ? "Disconnect anyway" : "Disconnect"}
      pendingLabel="Disconnecting…"
      onCloseAutoFocus={onCloseAutoFocus}
      onConfirm={disconnect}
    >
      {hostnames.length > 0 ? (
        <div className="space-y-1.5 text-sm">
          <p>These addresses stop working:</p>
          <ul
            aria-label="Addresses that stop working"
            tabIndex={0}
            className="max-h-48 space-y-0.5 overflow-y-auto rounded-md border bg-muted/30 px-3 py-2 font-mono text-xs [overflow-wrap:anywhere] focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
          >
            {hostnames.map((h) => (
              <li key={h}>{h}</li>
            ))}
          </ul>
        </div>
      ) : null}
    </ConfirmDialog>
  );
}
