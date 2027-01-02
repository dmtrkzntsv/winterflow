import { useId, useState, type ReactNode } from "react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import { useMemberKeys } from "@/hooks/use-member-keys";

type Person = { id: string; name: string };

const names = (list: string[]) =>
  list.length < 2 ? (list[0] ?? "") : `${list.slice(0, -1).join(", ")} and ${list[list.length - 1]}`;

// RemoveMemberDialog confirms removing a member. The recovery keys they made
// on connected servers go on signing in without their account, so it offers
// to delete those too, and names the servers it couldn't ask. onRemove
// removes the member (it reports its own failure and rejects); the keys go
// after it, so a refused removal deletes none, and one made until then goes
// too.
export function RemoveMemberDialog({
  open,
  onOpenChange,
  member,
  onRemove,
  onCloseAutoFocus,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  member: Person | null;
  onRemove: (member: Person) => Promise<void>;
  onCloseAutoFocus: (event: Event) => void;
}) {
  const { found, asked, offline, removeAll } = useMemberKeys(open ? (member?.id ?? null) : null);
  const [withKeys, setWithKeys] = useState(true);
  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) setWithKeys(true);
  }

  const confirm = async (m: Person) => {
    await onRemove(m);
    if (!withKeys) return;
    const left = await removeAll(m.id);
    if (left.servers.length === 0) return;
    // It stays until it is closed: nothing else says so once the member is gone.
    toast.warning(`${m.name} may still have recovery keys that sign in`, {
      description: `${left.reasons.join(" ")} Look for their keys on ${
        left.servers.length === 1 ? "its Recovery keys page" : `the Recovery keys pages of ${names(left.servers)}`
      }.`,
      duration: Infinity,
      closeButton: true,
    });
  };

  const keys = found?.keys ?? [];
  const unread = found?.unread ?? [];
  return (
    <ConfirmDialog
      open={open}
      onOpenChange={onOpenChange}
      title={`Remove ${member?.name ?? "this member"}?`}
      description="Their account, API tokens and access are deleted for good."
      confirmLabel="Remove member"
      pendingLabel="Removing…"
      onCloseAutoFocus={onCloseAutoFocus}
      onConfirm={() => (member ? confirm(member) : undefined)}
    >
      <div className="max-h-[50svh] space-y-3 overflow-y-auto text-sm empty:hidden">
        {asked + offline.length > 0 ? (
          <Choice checked={withKeys} onChange={setWithKeys}>
            Also delete the {keys.length === 0 ? "recovery keys" : keys.length === 1 ? "recovery key" : `${keys.length} recovery keys`} they
            made
            {keys.length > 0
              ? ` (on ${names([...new Set(keys.map((k) => k.server.name))])})`
              : asked === 0
                ? ""
                : found === null
                  ? " (looking for them…)"
                  : " (none found yet)"}
          </Choice>
        ) : null}
        {offline.length > 0 ? (
          <p className="text-muted-foreground">
            {names(offline)} {offline.length === 1 ? "is" : "are"} offline, so keys made there can't be deleted now.
            Delete them on its Recovery keys page once it is back.
          </p>
        ) : null}
        {unread.length > 0 ? (
          <p className="text-muted-foreground">
            The recovery keys on {names(unread)} couldn't be read. Check its Recovery keys page for keys they made.
          </p>
        ) : null}
      </div>
    </ConfirmDialog>
  );
}

function Choice({ checked, onChange, children }: { checked: boolean; onChange: (on: boolean) => void; children: ReactNode }) {
  const id = useId();
  return (
    <div className="flex items-start gap-3">
      <Checkbox id={id} className="mt-0.5" checked={checked} onCheckedChange={(v) => onChange(v === true)} />
      <Label htmlFor={id} className="cursor-pointer font-normal leading-snug [overflow-wrap:anywhere]">
        {children}
      </Label>
    </div>
  );
}
