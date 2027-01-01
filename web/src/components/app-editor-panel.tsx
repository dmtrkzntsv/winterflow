import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { AppEditor } from "@/components/app-editor";
import { ConfigBar } from "@/components/config-bar";
import { ErrorText } from "@/components/error-text";
import { LoadError, PageSpinner } from "@/components/page-states";
import { useApps } from "@/context/use-apps";
import { useServerPath } from "@/context/use-server-path";
import { useServers } from "@/context/use-servers";
import {
  buildSavePayload,
  emptyEditorState,
  shownErrors,
  stateFromDetail,
} from "@/lib/app-editor-io";
import { readAppDetail, seedAppDetail } from "@/hooks/use-app-detail";
import { appSaves, isStaleApp } from "@/lib/app-saves";
import { focusFirstInvalid, type FieldErrors } from "@/lib/field-errors";
import { appSub } from "@/lib/routes";
import { isManagedByTemplate } from "@/lib/templates";
import { TUNNEL, type AppEditorState, type IngressDomain } from "@/types/app-config";

const NO_ERRORS: FieldErrors = {};

const NONE_SAVED: IngressDomain[] = [];

// Refusal is what the API said of a save about a Cloudflare address: kept in
// the form (a toast would be gone before it is acted on) until the next edit
// or save. rowId is the address it names, "" when it is about the account.
type Refusal = { message: string; rowId: string };

// IN_USE starts the API's refusal of hostnames other apps of the server have,
// "; " between them (model.ErrDomainTaken).
const IN_USE = "domain already in use: ";

// cloudflareRefusal reads a failed save's message as one, or null for any
// other failure. The API's refusals of a hostname start with it.
function cloudflareRefusal(state: AppEditorState, message: string): Refusal | null {
  const rows = (state.config.ingress?.domains ?? []).filter((d) => d.via === TUNNEL);
  if (message.startsWith(IN_USE)) {
    const text = message.slice(IN_USE.length);
    const taken = rows.find((d) => `; ${text}`.includes(`; ${d.domain} is already used by app `));
    return taken ? { message: text, rowId: taken.id } : null;
  }
  const row = rows.find((d) => d.domain !== "" && message.startsWith(`${d.domain} `));
  if (row) return { message, rowId: row.id };
  return rows.length > 0 && message.includes("Cloudflare") ? { message, rowId: "" } : null;
}

// AppEditorPanel is the Configuration tab of a plain app: it loads the
// app's current version, lets the user edit what runs, and saves in place
// (app.save with the app id → new version + redeploy). A refused save
// marks each bad field with its message. onOpenHistory opens the page's
// History from the action bar. reloadSignal changes when History rolled the
// app back or deployed its draft, or an update pulled its source: the
// editor then reads the app again, or, when it holds unsaved edits, says so
// and blocks saving until Reload (a save from the old tree would silently
// undo the change). A save the agent refuses because the app was changed
// elsewhere ends the same way. onDirtyChange hears whether it holds unsaved edits (the
// page asks before leaving them), and false when it goes.
export function AppEditorPanel({
  appId,
  onOpenHistory,
  reloadSignal = 0,
  onDirtyChange,
}: {
  appId: string;
  onOpenHistory?: () => void;
  reloadSignal?: number;
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const { apps, saveApp, getApp, getPublicKey, refresh } = useApps();
  const { activeServer, loading: serversLoading } = useServers();
  // An editor that opened with ingress on keeps its Domains, checked and
  // sent, when ingress is switched off meanwhile: the hostnames stay the
  // app's and work again once it is on.
  const ingressNow = !serversLoading && Boolean(activeServer?.features?.ingress);
  const [ingressSeen, setIngressSeen] = useState(false);
  if (ingressNow && !ingressSeen) setIngressSeen(true);
  const domainsShown = ingressNow || ingressSeen;
  const toServer = useServerPath();
  const [state, setState] = useState<AppEditorState>(emptyEditorState);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // baseline is the loaded state serialized, so "unsaved changes" is a plain
  // comparison rather than per-field tracking.
  const [baseline, setBaseline] = useState("");
  // saved are the addresses as loaded.
  const [saved, setSaved] = useState(NONE_SAVED);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  // tried: a save was refused, so every field shows its message (and clears
  // it as it is fixed); refused counts the refusals, so each one opens the
  // sections holding a bad field again.
  const [tried, setTried] = useState(false);
  const [refused, setRefused] = useState(0);
  // triedDraft: the refused save was a draft's, whose rules the messages
  // then follow.
  const [triedDraft, setTriedDraft] = useState(false);
  // stale: the app changed (History, an update, someone elsewhere) while
  // this editor held edits.
  const [stale, setStale] = useState(false);
  // saves are this editor's since the read it shows: state, so that a save
  // takes the text and its base from one render.
  const [saves, setSaves] = useState(() => appSaves({}));
  const root = useRef<HTMLDivElement>(null);

  // Only the latest read may land: an older answer arriving last must not
  // overwrite a newer one, nor clear the stale notice it raised.
  const seq = useRef(0);
  // load reads the app: version names the one the list holds, so the
  // page's read of it is shared (readAppDetail); without it the read is
  // afresh (History or an update changed the app under the list, or a save
  // did), and seed is the version that fresh read is then shared as.
  const load = useCallback(async (version?: string, seed?: string) => {
    const mine = ++seq.current;
    setLoading(true);
    setError(null);
    try {
      const detail = version === undefined ? await getApp(appId) : await readAppDetail(getApp, appId, version);
      if (mine !== seq.current) return;
      // Only the latest read is shared: an older one landing last would
      // seed a tree a newer read has already replaced.
      if (version === undefined) seedAppDetail(appId, seed, detail);
      setSaves(appSaves({ base: detail.base }));
      const loaded = stateFromDetail(appId, detail);
      setState(loaded);
      setBaseline(JSON.stringify(loaded));
      setSaved(loaded.config.ingress?.domains ?? NONE_SAVED);
      setRefusal(null);
      setTried(false);
      setStale(false);
    } catch (e) {
      if (mine !== seq.current) return;
      setError(e instanceof Error ? e.message : "Failed to load app");
    } finally {
      if (mine === seq.current) setLoading(false);
    }
  }, [appId, getApp]);

  // The first read is of the version the list holds: the page's read of it.
  const listed = useRef(apps.find((a) => a.id === appId)?.version);
  useEffect(() => {
    void load(listed.current);
  }, [load]);

  const handleSave = async (draft: boolean) => {
    if (stale) return;
    if (Object.keys(shownErrors(state, domainsShown, saved, draft)).length > 0) {
      setTried(true);
      setTriedDraft(draft);
      setRefused((n) => n + 1);
      focusFirstInvalid(root.current);
      return;
    }
    setSaving(true);
    setRefusal(null);
    try {
      const payload = await buildSavePayload(state, getPublicKey, appId);
      const list = await saveApp({ ...payload, ...saves.next(), draft });
      toast.success(draft ? "Draft saved — not deployed yet" : "App updated");
      // Read the saved app afresh, so masked secrets and server-side
      // normalization are reflected: the version the list holds may not
      // have moved with the save. The page then shares that read.
      await load(undefined, list.find((a) => a.id === appId)?.version);
    } catch (e) {
      const message = e instanceof Error ? e.message : "";
      if (isStaleApp(message)) {
        setStale(true);
        return;
      }
      if (isManagedByTemplate(message)) {
        // A template instance took the app over (the list was stale): its
        // Configuration is the instance's variables, shown once the list
        // is read again.
        toast.error("This app is managed by a template", {
          description: "Change it through its variables, or detach it from the template in Settings first.",
        });
        void refresh();
        return;
      }
      const about = cloudflareRefusal(state, message);
      if (about) {
        setRefusal(about);
        return;
      }
      toast.error(draft ? "Failed to save draft" : "Failed to update app", {
        description: message || undefined,
      });
    } finally {
      setSaving(false);
    }
  };

  const dirty = useMemo(
    () => baseline !== "" && JSON.stringify(state) !== baseline,
    [state, baseline],
  );

  useEffect(() => {
    onDirtyChange?.(dirty);
  }, [dirty, onDirtyChange]);
  useEffect(() => () => onDirtyChange?.(false), [onDirtyChange]);

  // handled is the last reloadSignal acted on; the first value is the
  // mount's, whose load is the initial one.
  const handled = useRef(reloadSignal);
  useEffect(() => {
    if (reloadSignal === handled.current) return;
    handled.current = reloadSignal;
    if (dirty) setStale(true);
    else void load();
  }, [reloadSignal, dirty, load]);

  // The refusal takes the focus once Save is done with it.
  useEffect(() => {
    if (refusal) focusFirstInvalid(root.current);
  }, [refusal]);

  const found = tried ? shownErrors(state, domainsShown, saved, triedDraft) : NO_ERRORS;
  const errors = refusal?.rowId ? { [`domain:${refusal.rowId}`]: refusal.message, ...found } : found;
  const [firstKey, firstMessage] = Object.entries(errors)[0] ?? [];

  if (loading) return <PageSpinner />;

  if (error) return <LoadError message={error} onRetry={() => void load()} />;

  return (
    <div ref={root}>
      <ConfigBar
        status={
          errors.name ? (
            <span role="alert" tabIndex={-1} data-refusal className="text-destructive">
              This app has no name yet.{" "}
              {dirty ? (
                // Opening Settings would drop the edits made here.
                <>Save or discard your changes first, then name it in Settings.</>
              ) : (
                <>
                  <Link to={toServer(appSub(appId, "settings"))} className="font-medium underline underline-offset-4">
                    Name it in Settings
                  </Link>{" "}
                  first.
                </>
              )}
            </span>
          ) : firstKey ? (
            <span role="alert" tabIndex={-1} data-refusal className="text-destructive">
              Some fields need attention.
              {/* A redirect sits under "Advanced": say what is wrong there too. */}
              {firstKey.startsWith("redirect-") ? ` ${firstMessage}` : ""}
            </span>
          ) : dirty ? (
            <span className="inline-flex items-center gap-2 text-foreground">
              <span className="size-2 rounded-full bg-status-warn" aria-hidden />
              Unsaved changes
            </span>
          ) : undefined
        }
        dirty={dirty || stale}
        onOpenHistory={onOpenHistory}
        secondary={[
          {
            label: "Save draft",
            onSelect: () => void handleSave(true),
            disabled: saving || !dirty || stale,
            title: "Save a new version without redeploying",
          },
          { label: "Discard", onSelect: () => void load(), disabled: saving || !dirty },
        ]}
        primary={
          <Button onClick={() => void handleSave(false)} disabled={saving || !dirty || stale}>
            {saving ? "Saving…" : "Save & redeploy"}
          </Button>
        }
      />
      {stale ? (
        <div
          role="alert"
          className="mb-6 flex flex-wrap items-center gap-3 rounded-lg border border-status-warn/50 bg-muted/40 px-4 py-3 text-sm"
        >
          <span className="mr-auto">
            This app changed since you opened it. Reload to see the current version — your unsaved edits will be lost.
          </span>
          <Button size="sm" variant="outline" disabled={saving} onClick={() => void load()}>
            Reload
          </Button>
        </div>
      ) : null}
      {refusal && !refusal.rowId ? (
        <div tabIndex={-1} data-refusal className="mb-6 scroll-mt-32 rounded-lg border border-destructive/40 px-4 py-3 outline-none">
          <ErrorText alert icon text={refusal.message} />
        </div>
      ) : null}
      <AppEditor
        state={state}
        onChange={(next) => {
          setState(next);
          setRefusal(null);
        }}
        errors={errors}
        refused={refused}
        keepDomains={ingressSeen}
        savedDomains={saved}
      />
    </div>
  );
}
