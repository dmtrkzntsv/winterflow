import { useCallback, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { KeyRound, Plus } from "lucide-react";
import { Link } from "react-router-dom";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { CopyField } from "@/components/copy-field";
import { KeyCommand } from "@/components/key-command";
import { ListPlaceholder } from "@/components/list-placeholder";
import { PageHeader } from "@/components/page-header";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { RowMenu } from "@/components/row-menu";
import { Row, RowList, Section } from "@/components/section";
import { UnsavedChangesGuard } from "@/components/unsaved-changes-guard";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { AuthContext } from "@/context/auth-context-base";
import type { Server } from "@/context/servers-context-base";
import { useNotifications } from "@/context/use-notifications";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { returnFocusTo } from "@/lib/focus";
import {
  canGenerateKeys,
  createRecoveryKey,
  createRefused,
  deleteRecoveryKey,
  FEATURE_RECOVERY_KEYS,
  generateRecoveryKey,
  keyFile,
  labelProblem,
  readRecoveryKeys,
  type LocalConsole,
  type RecoveryKey,
  type RecoveryKeyList,
} from "@/lib/recovery-keys";
import { serverSettingsPath } from "@/lib/routes";
import { relativeTime } from "@/lib/utils";
import { newUUID } from "@/lib/uuid";

const SUBTITLE = "A key signs in to this server's own address, for when Winterflow cloud can't be reached. Each key signs in once.";
const NO_KEY = "This server has no recovery key that signs in.";
const NO_LABEL = "No label";

const errorText = (e: unknown) => (e instanceof Error ? e.message : "");
const signsIn = (list: RecoveryKeyList) => list.keys.some((k) => k.still_opens);

// useRecoveryKeys reads a server's keys (a command to its agent, so only
// while ask is true). After a failure the last list stays readable in list,
// with failed set.
function useRecoveryKeys(serverId: string, ask: boolean) {
  const { waitFor } = useNotifications();
  const [list, setList] = useState<RecoveryKeyList | null>(null);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  // Only the newest read is shown: one from before a change may end late.
  const newest = useRef(0);

  const reload = useCallback(async () => {
    const read = ++newest.current;
    setLoading(true);
    try {
      const next = await readRecoveryKeys(waitFor, serverId);
      if (read !== newest.current) return;
      setList(next);
      setFailed(false);
    } catch {
      if (read === newest.current) setFailed(true);
    } finally {
      if (read === newest.current) setLoading(false);
    }
  }, [waitFor, serverId]);

  useEffect(() => {
    if (!ask) return;
    void reload();
    const reads = newest;
    return () => void reads.current++;
  }, [ask, reload]);

  return { list, loading, failed, reload };
}

// RecoveryKeyReminder is the line on the server's page while no key signs
// in to its local UI; it says nothing when it can't tell.
export function RecoveryKeyReminder({ server, online }: { server: Server; online: boolean }) {
  const { list, failed } = useRecoveryKeys(server.id, online && !!server.features?.[FEATURE_RECOVERY_KEYS]);
  if (!list || failed || !list.console.enabled || signsIn(list)) return null;
  return (
    <Notice>
      {NO_KEY} You need one to sign in to it while Winterflow cloud can't be reached.{" "}
      <Link to={serverSettingsPath(server.id, "recovery-keys")} className="font-medium underline underline-offset-2">
        Add a recovery key
      </Link>
    </Notice>
  );
}

function Notice({ children }: { children: ReactNode }) {
  return (
    <div className="flex items-start gap-3 rounded-xl border px-4 py-3 text-sm">
      <KeyRound className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden />
      <p className="min-w-0 flex-1">{children}</p>
    </div>
  );
}

// RecoveryKeysSettings is one server's Recovery keys page.
export function RecoveryKeysSettings({ server, online }: { server: Server; online: boolean }) {
  const supported = !!server.features?.[FEATURE_RECOVERY_KEYS];
  const reachable = supported && online;
  const { list, loading, failed, reload } = useRecoveryKeys(server.id, reachable);
  const { waitFor } = useNotifications();
  const [adding, setAdding] = useState(false);
  const confirm = useConfirmTarget<RecoveryKey>();
  // The confirmation opens from a row's menu, which leaves with its row.
  const opener = useRef<HTMLElement | null>(null);
  const addButton = useRef<HTMLButtonElement | null>(null);

  const remove = async (key: RecoveryKey) => {
    try {
      await deleteRecoveryKey(waitFor, server.id, key.id);
    } catch (e) {
      toast.error("Couldn't delete the key", { description: errorText(e) });
      throw e;
    }
    toast.success("Key deleted");
    void reload();
  };

  const canMake = canGenerateKeys();
  const shown = reachable && !failed ? list : null;
  return (
    <div className="space-y-8">
      <PageHeader
        title="Recovery keys"
        subtitle={SUBTITLE}
        actions={
          shown && canMake ? (
            <Button ref={addButton} onClick={() => setAdding(true)}>
              <Plus className="size-4" /> Add key
            </Button>
          ) : undefined
        }
      />
      {!reachable ? (
        <p className="text-sm text-muted-foreground">
          {supported
            ? `${server.name} is offline. Its recovery keys can be read and changed once it is back.`
            : "Update the server's agent to use recovery keys."}
        </p>
      ) : shown ? (
        <>
          {shown.console.enabled ? null : (
            <p className="text-sm text-muted-foreground">
              The local UI is off on this server (WEB_PORT=0), so its keys can't be used until it is turned on.
            </p>
          )}
          {shown.console.enabled && !signsIn(shown) ? <Notice>{NO_KEY}</Notice> : null}
          {canMake ? null : (
            <p className="text-sm text-muted-foreground">
              This page is open over plain HTTP, where the browser can't make a key. Open it over HTTPS, or run{" "}
              <KeyCommand command={shown.console.command} /> on the server.
            </p>
          )}
          {shown.keys.length > 0 ? (
            <RowList label="Recovery keys">
              {shown.keys.map((key) => (
                <Row
                  key={key.id}
                  title={nameOf(key)}
                  description={
                    (key.made_by === "cli" ? "Made on the server" : `Made by ${key.made_by}`) +
                    `, ${relativeTime(new Date(key.created_at))}`
                  }
                  meta={usedText(key)}
                  actions={
                    <RowMenu
                      label={`Actions for ${nameOf(key)}`}
                      items={[
                        {
                          label: "Delete",
                          destructive: true,
                          onSelect: (trigger) => {
                            opener.current = trigger;
                            confirm.ask(key);
                          },
                        },
                      ]}
                    />
                  }
                />
              ))}
            </RowList>
          ) : null}
          {shown.console.enabled ? (
            <Section title="Where to use them" description="Open the server's own address and sign in with a key.">
              <ConsoleFacts console={shown.console} />
            </Section>
          ) : null}
        </>
      ) : (
        <ListPlaceholder loading={loading} failed="Couldn't read the recovery keys." onRetry={() => void reload()} />
      )}
      {/* Also while the server is offline: it may hold a key not saved yet. */}
      {list ? (
        <NewKeyDialog
          open={adding}
          onOpenChange={setAdding}
          server={server}
          console={list.console}
          onChanged={() => void reload()}
          onCloseAutoFocus={(e) => returnFocusTo(addButton)(e)}
        />
      ) : null}
      <ConfirmDialog
        open={confirm.open}
        onOpenChange={confirm.onOpenChange}
        title={confirm.target?.label ? `Delete ${confirm.target.label}?` : "Delete this key?"}
        description="It no longer signs in, and every browser signed in with it is signed out."
        confirmLabel="Delete key"
        pendingLabel="Deleting…"
        onCloseAutoFocus={(e) => returnFocusTo(opener, addButton)(e)}
        onConfirm={() => (confirm.target ? remove(confirm.target) : undefined)}
      />
    </div>
  );
}

const nameOf = (key: RecoveryKey) => key.label || NO_LABEL;

function usedText(key: RecoveryKey): string {
  if (!key.used_at) return "Not used";
  return key.still_opens ? "Used, still signs in until there is another key" : "Used, browsers signed in with it stay signed in";
}

// ConsoleFacts is what a key is used with: the addresses of the server's
// local UI and its certificate's fingerprint. They come from the server, so
// only a web address becomes a link.
function ConsoleFacts({ console }: { console: LocalConsole }) {
  return (
    <dl className="divide-y divide-border/70 rounded-xl border bg-card text-sm">
      <div className="grid gap-0.5 px-4 py-3">
        <dt className="text-muted-foreground">{console.urls.length === 1 ? "Address" : "Addresses"}</dt>
        {console.urls.length === 0 ? <dd>The server hasn't reported one.</dd> : null}
        {console.urls.map((url) => (
          <dd key={url} className="font-medium [overflow-wrap:anywhere]">
            {/^https?:\/\//.test(url) ? (
              <a href={url} target="_blank" rel="noreferrer" className="underline underline-offset-2">
                {url}
              </a>
            ) : (
              url
            )}
          </dd>
        ))}
      </div>
      {console.fingerprint ? (
        <div className="grid gap-0.5 px-4 py-3">
          <dt className="text-muted-foreground">SHA-256 fingerprint of its certificate</dt>
          <dd className="break-all font-mono text-xs">{console.fingerprint}</dd>
          <dd className="text-xs text-muted-foreground">
            The browser warns about this certificate the first time. Go on only if the fingerprint is the same.
          </dd>
        </div>
      ) : null}
    </dl>
  );
}

// Made is a key on its way: what the server was sent (or may have been) and
// the key itself, which stays in this dialog's memory.
type Made = { id: string; label: string; hash: string; shown: string };

// NewKeyDialog makes a key in the browser, sends the server its hash and
// then shows the key once. It can't be dismissed while the key is being
// sent or before "I saved it", and leaving the page asks first.
function NewKeyDialog({
  open,
  onOpenChange,
  server,
  console,
  onChanged,
  onCloseAutoFocus,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  server: Server;
  console: LocalConsole;
  onChanged: () => void;
  onCloseAutoFocus: (event: Event) => void;
}) {
  const { waitFor } = useNotifications();
  const [label, setLabel] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // unsure: a key the server may have added. It is sent again as it was
  // until the server added it or it is deleted: a refused try says nothing
  // about the one before it.
  const [unsure, setUnsure] = useState<Made | null>(null);
  const [made, setMade] = useState<Made | null>(null);

  const dismissKeysLeft = useContext(AuthContext)?.dismissKeysLeft;

  // discard deletes a key that nobody saw, in case the server added it.
  const discard = async (key: Made) => {
    try {
      await deleteRecoveryKey(waitFor, server.id, key.id);
    } catch {
      toast.warning(`A recovery key nobody has may be left on ${server.name}`, {
        description: `It would be in the list as ${key.label || NO_LABEL}. If it is, delete it there.`,
        duration: Infinity,
        closeButton: true,
      });
    }
  };
  // Leaving the page discards it too: an unsure key at once, one on its way
  // when its create ends (see create).
  const gone = useRef(false);
  const leave = useRef(() => {});
  useEffect(() => {
    leave.current = () => void (unsure && !busy && discard(unsure));
  });
  useEffect(() => {
    gone.current = false;
    return () => {
      gone.current = true;
      leave.current();
    };
  }, []);

  const close = () => {
    if (unsure) void discard(unsure).then(onChanged);
    setLabel("");
    setError("");
    setUnsure(null);
    setMade(null);
    onOpenChange(false);
  };

  const create = async () => {
    const problem = labelProblem(label);
    if (problem) {
      setError(problem);
      return;
    }
    setBusy(true);
    setError("");
    let key = unsure;
    try {
      key ??= { id: newUUID(), label: label.trim(), ...(await generateRecoveryKey()) };
      await createRecoveryKey(waitFor, server.id, { id: key.id, label: key.label, hash: key.hash });
      if (gone.current) return void discard(key);
      // The line that counts the keys left is out of date now.
      dismissKeysLeft?.();
      setUnsure(null);
      setMade(key);
      onChanged();
    } catch (e) {
      const unknown = !createRefused(e);
      if (gone.current) {
        if (key && (unsure || unknown)) void discard(key);
        return;
      }
      if (key && unknown) {
        setUnsure(key);
        setError("The server didn't answer, so the key may have been added. Try again with the same key.");
      } else {
        setError(errorText(e) || "Couldn't add the key.");
      }
    } finally {
      setBusy(false);
    }
  };

  const guard = (
    <UnsavedChangesGuard
      when={busy || unsure !== null || made !== null}
      stays={(next, current) => next.pathname === current.pathname}
      title={made ? "Leave without saving this key?" : "Leave before the key is added?"}
      description={
        made
          ? "It's shown only once. If you haven't saved it, delete it from the list and add another one."
          : "You haven't seen this key yet. If the server adds it, it is deleted again."
      }
      confirmLabel="Leave"
      cancelLabel="Stay"
    />
  );

  if (made) {
    return (
      <>
        {guard}
        <ResponsiveDialog
          open={open}
          onOpenChange={() => {}}
          locked
          onCloseAutoFocus={onCloseAutoFocus}
          title="Save this recovery key"
          description="It's shown only once. Keep it where you can reach it while Winterflow cloud is down."
          footer={
            <>
              <Button type="button" variant="outline" onClick={() => download(made.shown, server.name, console)}>
                Download
              </Button>
              {/* The key gives the form's submit button an element of its own.
                  The form is shown again while the dialog fades out, and one
                  shared button would submit it with this very click: a key
                  that nobody saw. */}
              <Button key="saved" type="button" onClick={close}>
                I saved it
              </Button>
            </>
          }
        >
          <CopyField value={made.shown} label="Recovery key" />
          {console.enabled ? (
            <div className="max-sm:mt-4">
              <ConsoleFacts console={console} />
            </div>
          ) : null}
        </ResponsiveDialog>
      </>
    );
  }

  return (
    <>
      {guard}
      <ResponsiveDialog
        open={open}
        onOpenChange={(next) => !next && close()}
        locked={busy}
        onCloseAutoFocus={onCloseAutoFocus}
        title="Add recovery key"
        description="The key is made in this browser. The server gets only its hash."
        footer={
          <>
            <Button type="button" variant="outline" disabled={busy} onClick={close}>
              Cancel
            </Button>
            <Button type="submit" form="recovery-key-form" disabled={busy}>
              {busy ? "Creating…" : unsure ? "Try again" : "Create key"}
            </Button>
          </>
        }
      >
        <form
          id="recovery-key-form"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (open && !busy) void create(); // closing, it still fades out
          }}
        >
          <div className="space-y-2">
            <Label htmlFor="recovery-key-label">Label</Label>
            <Input
              id="recovery-key-label"
              value={label}
              placeholder="Where you keep it"
              autoComplete="off"
              disabled={busy || unsure !== null}
              onChange={(e) => setLabel(e.target.value)}
            />
          </div>
          {error ? (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          ) : null}
        </form>
      </ResponsiveDialog>
    </>
  );
}

// download hands the key over as a text file, made in the browser.
function download(shown: string, serverName: string, console: LocalConsole) {
  const url = URL.createObjectURL(new Blob([keyFile(shown, serverName, console)], { type: "text/plain" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = "winterflow-recovery-key.txt";
  a.click();
  // Revoked a moment later: some browsers start the download after click().
  window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
}
