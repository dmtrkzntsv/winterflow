import { useRef, useState } from "react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { StatusPill } from "@/components/status";
import { Button } from "@/components/ui/button";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { publicationInfo, type DNSRecord, type Publication } from "@/lib/cloudflare";
import { returnFocusTo } from "@/lib/focus";
import { cn } from "@/lib/utils";

const recordText = (r: DNSRecord) => `${r.type} ${r.content}`;

function RecordList({ records, className }: { records: DNSRecord[]; className?: string }) {
  return (
    <ul aria-label="DNS records" className={cn("space-y-0.5 font-mono text-xs [overflow-wrap:anywhere]", className)}>
      {records.map((r) => (
        <li key={r.id}>{recordText(r)}</li>
      ))}
    </ul>
  );
}

// noteOf is what a status means for the person when the API gives no text.
function noteOf(p: Publication): string {
  switch (p.status) {
    case "conflict":
      return p.conflict.length === 1
        ? `${p.hostname} already has a DNS record: ${recordText(p.conflict[0])}`
        : `${p.hostname} already has DNS records:`;
    case "unclaimed":
      return "The app has this address, but it isn't published.";
    case "disconnected":
      return "It is published again once an account is connected.";
    case "offline":
      return "Winterflow goes on when the server is back.";
    default:
      return "";
  }
}

export type PublicationStatusProps = {
  publication: Publication;
  // Each action's button shows only with its handler and in a status it
  // helps. A handler that rejects is reported here, in a toast.
  // onReplace gets the records the person agreed to replace.
  onReplace?: (records: DNSRecord[]) => Promise<void>;
  onPublish?: () => Promise<void>;
  onRetry?: () => Promise<void>;
  className?: string;
};

// PublicationStatus is the one place that turns a published address's
// status into words and buttons. It asks before replacing records itself.
export function PublicationStatus({ publication: p, onReplace, onPublish, onRetry, className }: PublicationStatusProps) {
  const [busy, setBusy] = useState(false);
  // The records as shown when the question was asked: a read that lands
  // meanwhile must not change what the person agrees to.
  const replacing = useConfirmTarget<Publication>();
  const replaceButton = useRef<HTMLButtonElement>(null);
  // root takes the focus once the button has gone with the conflict.
  const root = useRef<HTMLDivElement>(null);
  const note = noteOf(p);

  const run = async (action: () => Promise<void>, failed: string) => {
    setBusy(true);
    try {
      await action();
    } catch (e) {
      toast.error(failed, { description: e instanceof Error ? e.message : undefined });
    } finally {
      setBusy(false);
    }
  };

  const replace = async (target: Publication) => {
    try {
      if (!onReplace) throw new Error("The Cloudflare connection was changed meanwhile.");
      await onReplace(target.conflict);
    } catch (e) {
      toast.error("Couldn't replace the DNS records", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
  };

  const shown = replacing.target?.conflict ?? [];
  const canRetry = onRetry && p.status !== "live" && (p.status === "error" || p.error !== "");
  const button = (label: string, onClick: () => void) => (
    <Button type="button" size="sm" variant="outline" disabled={busy} aria-label={`${label} ${p.hostname}`} onClick={onClick}>
      {label}
    </Button>
  );

  return (
    <div
      ref={root}
      tabIndex={-1}
      className={cn("space-y-1.5 rounded-sm text-xs outline-none focus-visible:ring-1 focus-visible:ring-ring", className)}
    >
      <div className="flex flex-wrap items-center gap-2">
        <StatusPill status={publicationInfo(p.status)} />
        {onPublish && p.status === "unclaimed" ? button("Publish", () => void run(onPublish, "Couldn't publish the address")) : null}
        {onReplace && p.status === "conflict" && p.conflict.length > 0 ? (
          <Button
            ref={replaceButton}
            type="button"
            size="sm"
            variant="outline"
            aria-label={`Replace ${p.hostname}`}
            onClick={() => replacing.ask(p)}
          >
            Replace
          </Button>
        ) : null}
        {canRetry ? button("Retry", () => void run(onRetry, "Couldn't try again")) : null}
      </div>
      {note ? <p className="text-muted-foreground [overflow-wrap:anywhere]">{note}</p> : null}
      {p.status === "conflict" && p.conflict.length > 1 ? <RecordList records={p.conflict} className="text-muted-foreground" /> : null}
      {p.error && p.status !== "live" ? (
        <p className={cn("[overflow-wrap:anywhere]", p.status === "error" ? "text-destructive" : "text-foreground")}>{p.error}</p>
      ) : null}
      <ConfirmDialog
        open={replacing.open}
        onOpenChange={replacing.onOpenChange}
        title={shown.length === 1 ? "Replace this DNS record?" : "Replace these DNS records?"}
        description={
          <>
            <span className="[overflow-wrap:anywhere] font-medium text-foreground">{replacing.target?.hostname}</span> will lead to the app
            instead. Whatever uses the address now stops working. Winterflow doesn't put the old{" "}
            {shown.length === 1 ? "record" : "records"} back, also not when you stop publishing the app.
          </>
        }
        confirmLabel="Replace"
        pendingLabel="Replacing…"
        onCloseAutoFocus={returnFocusTo(replaceButton, root)}
        onConfirm={() => (replacing.target ? replace(replacing.target) : undefined)}
      >
        <RecordList records={shown} className="rounded-md border bg-muted/30 px-3 py-2" />
      </ConfirmDialog>
    </div>
  );
}
