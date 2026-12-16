import { useState, type ReactNode } from "react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { ErrorText } from "@/components/error-text";
import { ProblemList } from "@/components/server-settings/problem-list";
import { Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import {
  ANSWER_LOST,
  CHANGED_ON_SERVER,
  UPDATE_AGENT_HINT,
  useSectionSave,
  type Confirmation,
  type SectionName,
  saveRepairs,
  type SectionProps,
  type useSectionForm,
} from "@/components/server-settings/section-state";
import type { Problem } from "@/lib/server-settings";

// SectionShell is one settings section: its problems above it, why it
// can't be changed (an older agent, not reported yet, offline), and the
// form with its own Save, also offered unchanged while a save would clear
// one of the section's problems. build makes the section from the fields;
// confirm, when it answers a text, asks before saving. busy holds Save
// while another call of the section runs; problemAction hears whether a
// save is under way.
export function SectionShell<V, F>({
  title,
  description,
  section,
  props,
  form,
  successText,
  build,
  confirm,
  problemAction,
  extraStatus,
  busy = false,
  onSaveStart,
  children,
}: {
  title: string;
  description: ReactNode;
  section: Exclude<SectionName, "exec">;
  props: SectionProps;
  form: ReturnType<typeof useSectionForm<V, F>>;
  successText: string;
  // build is the section to save, or null while a field is invalid.
  build: () => V | null;
  confirm?: (next: V, current: V) => Confirmation | null;
  problemAction?: (p: Problem, saving: boolean) => ReactNode;
  extraStatus?: ReactNode;
  busy?: boolean;
  // onSaveStart hears that Save was pressed (and confirmed).
  onSaveStart?: () => void;
  children: (editable: boolean) => ReactNode;
}) {
  const { state, online, supported } = props;
  const save = useSectionSave(section, props);
  const [asking, setAsking] = useState<{ next: V; text: Confirmation } | null>(null);
  const answer = state.answer;
  const reported = form.stored !== undefined;
  const editable = online && supported && reported && !save.saving && !busy;
  const next = form.form ? build() : null;
  const canSubmit = editable && (form.dirty || saveRepairs(answer?.problems, section)) && next !== null;

  const run = (value: V) => {
    onSaveStart?.();
    void save.run(value, form, {
      onSaved: () => toast.success(successText),
    });
  };

  const submit = () => {
    if (!canSubmit || !next || !form.loaded) return;
    const text = confirm?.(next, form.loaded.value) ?? null;
    if (text) setAsking({ next, text });
    else run(next);
  };

  let body: ReactNode;
  if (!answer && state.error) body = <ErrorText text={state.error} prefix="Couldn't read the settings: " />;
  else if (!answer) {
    body = (
      <div className="flex justify-center py-4">
        <Spinner />
      </div>
    );
  } else if (!supported && !reported) body = <p className="text-sm text-muted-foreground">{UPDATE_AGENT_HINT}</p>;
  else if (!reported) body = <p className="text-sm text-muted-foreground">The agent hasn't reported these settings yet.</p>;
  else {
    const status = [
      !online ? `Server is offline.${answer.updated_at ? ` As of ${new Date(answer.updated_at).toLocaleString()}.` : ""}` : "",
      !supported ? UPDATE_AGENT_HINT : "",
    ]
      .filter(Boolean)
      .join(" ");
    body = (
      <form
        className="space-y-4 rounded-xl border bg-card p-4"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        {status ? <p className="text-xs text-muted-foreground">{status}</p> : null}
        {extraStatus}
        {form.changedOnServer ? (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-md bg-status-warn/15 px-3 py-2 text-sm">
            <span>{CHANGED_ON_SERVER}</span>
            <Button type="button" size="sm" variant="outline" onClick={form.reloadForm}>
              Reload
            </Button>
          </div>
        ) : null}
        {children(editable)}
        {save.lost ? <p className="text-sm text-status-warn">{ANSWER_LOST}</p> : null}
        {save.error ? <ErrorText text={save.error} prefix="Couldn't save: " alert /> : null}
        <div className="flex justify-end gap-2">
          {form.dirty && !save.saving ? (
            <Button type="button" variant="ghost" onClick={form.reset}>
              Reset
            </Button>
          ) : null}
          <Button type="submit" disabled={!canSubmit}>
            {save.saving ? "Saving…" : "Save"}
          </Button>
        </div>
      </form>
    );
  }

  return (
    <Section title={title} description={description}>
      {answer ? <ProblemList problems={answer.problems} section={section} action={problemAction && ((p) => problemAction(p, save.saving))} /> : null}
      {body}
      <ConfirmDialog
        open={asking !== null}
        onOpenChange={(open) => {
          if (!open) setAsking(null);
        }}
        title={asking?.text.title ?? ""}
        description={asking?.text.description}
        confirmLabel={asking?.text.confirmLabel ?? "Save"}
        onConfirm={() => {
          if (asking) run(asking.next);
          setAsking(null);
        }}
      />
    </Section>
  );
}

// SwitchField is an on/off setting: its label and hint left, the switch
// right.
export function SwitchField({
  id,
  label,
  hint,
  checked,
  disabled,
  onChange,
}: {
  id: string;
  label: string;
  hint?: ReactNode;
  checked: boolean;
  disabled?: boolean;
  onChange: (on: boolean) => void;
}) {
  return (
    <div className="flex items-start justify-between gap-4">
      <div className="min-w-0 space-y-0.5">
        <Label htmlFor={id}>{label}</Label>
        {hint ? <p className="text-xs text-muted-foreground">{hint}</p> : null}
      </div>
      <Switch id={id} checked={checked} disabled={disabled} onCheckedChange={onChange} />
    </div>
  );
}
