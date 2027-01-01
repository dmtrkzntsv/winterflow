import { useEffect, useState } from "react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { InlineError } from "@/components/inline-error";
import { accessWords, cannotCleanUp, disconnectAccount, type CloudflareConnection, type PublicationState } from "@/lib/cloudflare";

// UNAFFECTED: these don't lead to the server now, so nothing goes offline.
const UNAFFECTED = new Set<PublicationState>(["conflict", "unclaimed", "removing", "disconnected"]);

// situation is what a forced disconnect depends on. A new token shows in the
// state or, where that stays active, in the time the domains were read (a
// token that can't be used reads none).
const situation = (c: CloudflareConnection | null) =>
  c ? `${c.state}/${c.state === "disconnecting" && c.error !== ""}/${c.zones_at}` : "";

// DisconnectDialog asks before the account is disconnected, naming the
// addresses that go offline. Where Winterflow can't remove what it made (a
// refused token, a disconnect that fails, or the API says so when asked),
// the person may disconnect anyway and is told what that leaves. connection
// is the current one: the question is about the one at opening, and one to
// disconnect anyway closes when that changed, so nobody forgets an account
// that was repaired meanwhile. A plain one stays: the API checks it.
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
  const [asked, setAsked] = useState(connection);
  // refusal is the API's answer to a plain disconnect that can't clean up.
  const [refusal, setRefusal] = useState("");
  const [busy, setBusy] = useState(false);
  const [wasOpen, setWasOpen] = useState(false);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setAsked(connection);
      setRefusal("");
      setBusy(false);
    }
  }

  const refused = asked?.state === "unauthorized";
  const failing = asked?.state === "disconnecting";
  const force = refused || failing || refusal !== "";
  const changed = open && wasOpen && force && situation(connection) !== situation(asked);
  useEffect(() => {
    // Its own disconnect changes the connection too.
    if (!changed || busy) return;
    toast.error("The Cloudflare connection was changed meanwhile", { description: "Look at it again before you disconnect." });
    onOpenChange(false);
  }, [changed, busy, onOpenChange]);

  const hostnames = (asked?.publications ?? []).filter((p) => !UNAFFECTED.has(p.status)).map((p) => p.hostname);

  const disconnect = async () => {
    let left: string[];
    setBusy(true);
    try {
      left = await disconnectAccount(force);
    } catch (e) {
      setBusy(false);
      if (!force && cannotCleanUp(e)) {
        // The refusal is about the connection as it was when asked.
        setAsked(connection);
        setRefusal((e as Error).message);
      } else toast.error("Couldn't disconnect", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
    await onDisconnected(left);
  };

  const words = accessWords(asked ?? { auth: "" });
  const why = failing
    ? `Winterflow is still trying: the error may pass, or ${asked.auth === "oauth" ? "connecting again" : "a new token"} may help.`
    : refused
      ? `${words.refused} To have them removed, ${words.renew.toLowerCase()} first.`
      : "It can't remove them now.";

  return (
    <ConfirmDialog
      open={open}
      onOpenChange={onOpenChange}
      title={force ? "Disconnect without cleaning up?" : "Disconnect Cloudflare?"}
      description={
        force
          ? `If you do this, Winterflow stops trying to remove its tunnels and DNS records at Cloudflare and forgets the account. You remove what is left yourself: you get a list of it. ${why}`
          : "Winterflow removes the tunnels and DNS records it made at Cloudflare, then forgets the account. Your apps keep their addresses and are published again once you connect an account."
      }
      confirmLabel={force ? "Disconnect anyway" : "Disconnect"}
      pendingLabel="Disconnecting…"
      onCloseAutoFocus={onCloseAutoFocus}
      onConfirm={disconnect}
    >
      {refusal ? <InlineError>{refusal}</InlineError> : null}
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
