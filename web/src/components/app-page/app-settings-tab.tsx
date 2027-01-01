import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Trash2 } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import type { Ownership } from "@/components/app-page/ownership";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { AppLookPicker } from "@/components/app-look-picker";
import { InlineError } from "@/components/inline-error";
import { Section } from "@/components/section";
import type { App } from "@/context/apps-context-base";
import { useApps } from "@/context/use-apps";
import { useTemplatesApi } from "@/hooks/use-templates-api";
import { saveAppDetails, type AppDetailsInput } from "@/lib/app-details-save";
import { stateFromDetail } from "@/lib/app-editor-io";
import { DEFAULT_APP_COLOR, suggestAppLook } from "@/lib/app-look";
import { isStaleApp } from "@/lib/app-saves";
import { isManagedByTemplate } from "@/lib/templates";
import { cn } from "@/lib/utils";

type FormState = { stored: AppDetailsInput; form: AppDetailsInput; base: string | null };

// withChanges is form with the fields that differ between two reads of the
// app taken from the later one.
function withChanges(form: AppDetailsInput, from: AppDetailsInput, to: AppDetailsInput): AppDetailsInput {
  return {
    name: to.name !== from.name ? to.name : form.name,
    icon: to.icon !== from.icon ? to.icon : form.icon,
    color: to.color !== from.color ? to.color : form.color,
    description: to.description !== from.description ? to.description : form.description,
  };
}

// GeneralSection edits how the app appears: name, icon, colour and
// description, with one Save (see saveAppDetails for what each part does).
// Name, icon and colour come from the app list at once, then all of it from a
// read of the app, which the save is based on. An app a template manages
// changes its name only: the rest is its template's (the API refuses its
// save).
function GeneralSection({ app, ownership, running }: { app: App; ownership: Ownership; running: boolean }) {
  const deps = useApps();
  const { getApp, refresh } = deps;
  // Managed while an instance manages the app, or while that is not known
  // yet (read, or failed): an app whose instance is gone is an ordinary app.
  const managed = ownership !== null && (ownership.instance !== null || ownership.loading || ownership.error !== "");
  const templateName = ownership?.instance?.template_name;
  const shown = { name: app.name, icon: app.icon ?? "", color: app.color || DEFAULT_APP_COLOR };
  // base identifies the read stored is from: null until the app was read,
  // while stored holds the list's fields.
  const [{ stored, form, base }, setState] = useState<FormState>(() => {
    const listed = { ...shown, description: "" };
    return { stored: listed, form: listed, base: null };
  });
  const setForm = (change: (form: AppDetailsInput) => AppDetailsInput) => setState((s) => ({ ...s, form: change(s.form) }));
  const [readError, setReadError] = useState("");
  const [saving, setSaving] = useState(false);
  // stale: a save was refused, as the app was changed elsewhere.
  const [stale, setStale] = useState(false);

  // read reads the app's details. The form takes the fields that changed
  // since its last read (a rename made elsewhere), so that the next Save
  // doesn't revert them, and keeps what the user typed in the others; with
  // reload it takes them all. Only the latest read lands.
  const seq = useRef(0);
  const read = useCallback(
    async (reload = false) => {
      const mine = ++seq.current;
      setReadError("");
      try {
        const detail = await getApp(app.id);
        if (mine !== seq.current) return;
        const config = stateFromDetail(app.id, detail).config;
        const next: AppDetailsInput = {
          name: config.name || app.name,
          icon: config.icon ?? "",
          color: config.color || DEFAULT_APP_COLOR,
          description: config.description ?? "",
        };
        setState((s) => ({ stored: next, form: reload ? next : withChanges(s.form, s.stored, next), base: detail.base ?? "" }));
        setStale(false);
      } catch (e) {
        if (mine === seq.current) setReadError(e instanceof Error ? e.message : "the agent didn't answer");
      }
    },
    [app.id, app.name, getApp],
  );

  // Read at first and again when the listed details change, but not while
  // saving: a save reads once it ended.
  const busy = useRef(false);
  useEffect(() => {
    if (!busy.current) void read();
  }, [read, shown.icon, shown.color]);

  const unread = base === null;
  const dirty =
    form.name.trim() !== stored.name.trim() ||
    form.icon !== stored.icon ||
    form.color !== stored.color ||
    form.description !== stored.description;
  const canSave = dirty && form.name.trim() !== "" && !saving && !stale;

  const save = async () => {
    setSaving(true);
    busy.current = true;
    try {
      const result = await saveAppDetails(deps, app.id, base, stored, form, running);
      if (result.saved === "none") toast.success("App renamed");
      else if (result.saved === "deployed") toast.success("Saved");
      else toast.success("Saved", { description: "It goes live with the app's next deploy." });
      // The save is the new truth: the form is clean now, whether or not the
      // read that confirms it succeeds.
      setState((s) => ({ ...s, stored: s.form }));
      await read();
    } catch (e) {
      const message = e instanceof Error ? e.message : "";
      if (isStaleApp(message)) {
        setStale(true);
        return;
      }
      if (isManagedByTemplate(message)) {
        toast.error("This app is managed by a template", {
          description: "Its icon, colour and description come from the template.",
        });
        void refresh();
      } else {
        toast.error("Couldn't save", { description: message || undefined });
      }
      // Part of it may have gone through (the rename, or a save whose deploy
      // failed): the next Save starts from the app as it is now.
      await read();
    } finally {
      busy.current = false;
      setSaving(false);
    }
  };

  return (
    <Section title="General" description="How the app appears in the sidebar and the app list.">
      <form
        className={cn(CARD, "grid gap-4")}
        onSubmit={(e) => {
          e.preventDefault();
          if (canSave) void save();
        }}
      >
        <div className="grid grid-cols-[auto_minmax(0,1fr)] items-end gap-3">
          <AppLookPicker
            name={form.name}
            icon={form.icon}
            color={form.color}
            disabled={managed || saving}
            onPick={(look) => setForm((f) => ({ ...f, ...look }))}
            onReset={() => setForm((f) => ({ ...f, ...suggestAppLook(f.name) }))}
          />
          <div className="grid gap-1.5">
            <Label htmlFor="app-name">Name</Label>
            <Input
              id="app-name"
              aria-label="App name"
              className="max-sm:h-10"
              value={form.name}
              disabled={saving}
              onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
            />
          </div>
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor="app-description">Description</Label>
          <Input
            id="app-description"
            className="max-sm:h-10"
            value={form.description}
            placeholder={unread && !readError ? "Loading…" : "Optional"}
            disabled={managed || saving || unread}
            onChange={(e) => setForm((f) => ({ ...f, description: e.target.value }))}
          />
        </div>
        {readError ? (
          <InlineError>
            Couldn't read the description: {readError}.{" "}
            <button type="button" className="min-h-10 underline underline-offset-4 sm:min-h-0" onClick={() => void read()}>
              Retry
            </button>
          </InlineError>
        ) : null}
        {stale ? (
          <InlineError>
            This app was changed meanwhile. Reload to see its current details — your changes here will be lost.{" "}
            <button type="button" className="min-h-10 underline underline-offset-4 sm:min-h-0" onClick={() => void read(true)}>
              Reload
            </button>
          </InlineError>
        ) : null}
        {managed ? (
          <p className="text-xs text-muted-foreground">
            Icon, colour and description are set by {templateName ? `template ${templateName}` : "its template"}.
          </p>
        ) : null}
        <div className="flex justify-end">
          <Button type="submit" className="max-sm:h-10" disabled={!canSave}>
            {saving ? "Saving…" : "Save"}
          </Button>
        </div>
      </form>
    </Section>
  );
}

// CARD frames each section's body (General's form, Template's and the
// Danger zone's line and button) alike.
const CARD = "rounded-xl border bg-card p-4";

// ActionCard is a section's one line of explanation and its button, side by
// side (stacked on a phone).
function ActionCard({ text, className, children }: { text: string; className?: string; children: ReactNode }) {
  return (
    <div className={cn(CARD, "flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between", className)}>
      <p className="text-sm text-muted-foreground">{text}</p>
      <div className="shrink-0">{children}</div>
    </div>
  );
}

// TemplateSection starts a template from a plain app, or detaches a
// template-managed one (once its first deploy from the template went
// through: the API detaches only a created instance). Nothing while the
// instance is still read (or its read failed); an app whose instance is
// gone is an ordinary app, which can start a template.
function TemplateSection({
  ownership,
  onDetached,
  onSaveAsTemplate,
  savingTemplate,
}: {
  ownership: Ownership;
  onDetached: () => void;
  onSaveAsTemplate: () => void;
  savingTemplate: boolean;
}) {
  const templatesApi = useTemplatesApi();
  const [confirm, setConfirm] = useState(false);
  const instance = ownership?.instance ?? null;
  if (ownership && !instance && (ownership.loading || ownership.error !== "")) return null;

  if (!instance) {
    return (
      <Section title="Template">
        <ActionCard text="Start a template from this app: its files, name, icon and colour. Its variable values, hostnames and backups stay with the app, which stays as it is.">
          <Button variant="outline" className="max-sm:h-10" disabled={savingTemplate} onClick={onSaveAsTemplate}>
            Save as template
          </Button>
        </ActionCard>
      </Section>
    );
  }

  const detach = async () => {
    try {
      await templatesApi.unlinkInstance(instance.server_id, instance.key);
      toast.success("Detached from the template");
      onDetached();
    } catch (e) {
      toast.error("Detach failed", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
  };

  return (
    <Section title="Template">
      {instance.state !== "created" ? (
        <p className={cn(CARD, "text-sm text-muted-foreground")}>
          Managed by template {instance.template_name}. Detach becomes available once its first deploy from the template succeeds.
        </p>
      ) : (
        <ActionCard text={`Managed by template ${instance.template_name}: its files and values change through the template.`}>
          <Button variant="outline" className="max-sm:h-10" onClick={() => setConfirm(true)}>
            Detach from template
          </Button>
        </ActionCard>
      )}
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        title={`Detach from ${instance.template_name}?`}
        description="The app becomes an ordinary app you can edit freely; template updates no longer reach it."
        confirmLabel="Detach"
        pendingLabel="Detaching…"
        destructive={false}
        onConfirm={detach}
      />
    </Section>
  );
}

// AppSettingsTab is the app page's Settings tab: General (name, icon,
// colour, description), Template (Save as / Detach) and the Danger zone
// (Delete, through the page's one Delete dialog).
export function AppSettingsTab({
  app,
  ownership,
  running,
  onDetached,
  onSaveAsTemplate,
  savingTemplate,
  onDelete,
}: {
  app: App;
  ownership: Ownership;
  running: boolean;
  onDetached: () => void;
  onSaveAsTemplate: () => void;
  savingTemplate: boolean;
  onDelete: () => void;
}) {
  return (
    <div className="max-w-3xl space-y-10">
      <GeneralSection app={app} ownership={ownership} running={running} />
      <TemplateSection
        ownership={ownership}
        onDetached={onDetached}
        onSaveAsTemplate={onSaveAsTemplate}
        savingTemplate={savingTemplate}
      />
      <Section title="Danger zone">
        <ActionCard
          className="border-destructive/30"
          text="Stops the containers and removes the deployment and its history. Volumes and backups are kept unless you choose otherwise."
        >
          <Button
            variant="outline"
            className="border-destructive/40 text-destructive hover:bg-destructive/10 hover:text-destructive max-sm:h-10"
            onClick={onDelete}
          >
            <Trash2 className="size-4" aria-hidden /> Delete app…
          </Button>
        </ActionCard>
      </Section>
    </div>
  );
}
