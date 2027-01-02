import { useId, useState, type ReactNode } from "react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import { useMemberKeys, type MemberKey } from "@/hooks/use-member-keys";

type Person = { id: string; name: string; email: string };

const names = (list: string[]) =>
  list.length < 2 ? (list[0] ?? "") : `${list.slice(0, -1).join(", ")} and ${list[list.length - 1]}`;

const idOf = ({ server, key }: MemberKey) => `${server.id}/${key.id}`;

// RemoveMemberDialog confirms removing a member. The recovery keys they made
// on connected servers go on signing in without their account, so it offers
// to delete those too, and names the servers it couldn't ask. onRemove
// removes the member (it reports its own failure and rejects); the keys go
// after it, so a refused removal deletes none.
export function RemoveMemberDialog({
  open,
  onOpenChange,
  member,
  members,
  onRemove,
  onCloseAutoFocus,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  member: Person | null;
  members: Person[];
  onRemove: (member: Person) => Promise<void>;
  onCloseAutoFocus: (event: Event) => void;
}) {
  const keys = useMemberKeys(open ? member : null, members);
  // Theirs are deleted unless this is unticked; a key that may not be
  // theirs only when it is ticked itself.
  const [withKeys, setWithKeys] = useState(true);
  const [ticked, setTicked] = useState<string[]>([]);
  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setWithKeys(true);
      setTicked([]);
    }
  }

  const confirm = async (m: Person) => {
    const { keys: all } = await keys.settled();
    // Found only after the click: ask about them before anything is done.
    if (keys.found === null && all.some((k) => !k.sure)) throw new Error("Keys to ask about were found");
    await onRemove(m);
    const failed = await keys.remove(all.filter((k) => (k.sure ? withKeys : ticked.includes(idOf(k)))));
    if (failed.length > 0) {
      toast.error("Some recovery keys still sign in", {
        description: `${failed.join(" ")} Delete them on the server's Recovery keys page.`,
      });
    }
  };

  const sure = keys.found?.keys.filter((k) => k.sure) ?? [];
  const unsure = keys.found?.keys.filter((k) => !k.sure) ?? [];
  const offline = keys.offline;
  const unread = keys.found?.unread ?? [];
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
        {keys.found === null && keys.asked > 0 ? (
          <Choice checked={withKeys} onChange={setWithKeys}>
            Also delete the recovery keys they made (looking for them…)
          </Choice>
        ) : null}
        {sure.length > 0 ? (
          <Choice checked={withKeys} onChange={setWithKeys}>
            Also delete the {sure.length === 1 ? "recovery key" : `${sure.length} recovery keys`} they made (on{" "}
            {names([...new Set(sure.map((k) => k.server.name))])})
          </Choice>
        ) : null}
        {unsure.length > 0 ? (
          <>
            <p>
              These recovery keys were made by someone who isn't in the member list under that address. Tick the ones{" "}
              {member?.name} made to delete them.
            </p>
            {unsure.map((k) => (
              <Choice
                key={idOf(k)}
                checked={ticked.includes(idOf(k))}
                onChange={(on) => setTicked((t) => (on ? [...t, idOf(k)] : t.filter((id) => id !== idOf(k))))}
              >
                {k.key.label || "No label"} on {k.server.name}, made by {k.key.made_by}
              </Choice>
            ))}
          </>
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
