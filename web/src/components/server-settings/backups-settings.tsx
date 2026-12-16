import { FormField } from "@/components/form-field";
import { SectionShell } from "@/components/server-settings/section-form";
import { parseNumber, useSectionForm, type SectionProps } from "@/components/server-settings/section-state";
import { Input } from "@/components/ui/input";
import { SERVER_LIMITS, shortensRetention, type BackupSettings } from "@/lib/server-settings";

type Form = { days: string };

const toForm = (s: BackupSettings): Form => ({ days: String(s.retention_days) });

const days = (n: number) => `${n} ${n === 1 ? "day" : "days"}`;

// BackupsSettings is how long the server keeps backup copies. Shortening
// it asks first: the cleanup deletes what is older. So does a save while
// cleanup is paused: the value shown may be shorter than the one meant,
// and the save resumes the cleanup.
export function BackupsSettings(props: SectionProps) {
  const form = useSectionForm<BackupSettings, Form>("backups", props.state, toForm);
  const cleanupPaused = !!props.state.answer?.problems.some((p) => p.id === "backups.cleanup");
  const parsed = form.form ? parseNumber(form.form.days, { min: 1, max: SERVER_LIMITS.retentionDays, allowZero: true }) : null;
  const error = parsed && "error" in parsed ? parsed.error : undefined;

  return (
    <SectionShell
      title="Backups"
      description="How long backup copies are kept. A change applies at the next backup and the next daily cleanup."
      section="backups"
      props={props}
      form={form}
      successText="Backup settings saved"
      build={() => (parsed && "value" in parsed ? { retention_days: parsed.value } : null)}
      confirm={(next, current) =>
        shortensRetention(current.retention_days, next.retention_days)
          ? {
              title: "Delete older backup copies?",
              description: `Copies older than ${days(next.retention_days)} will be deleted. This can't be undone.`,
              confirmLabel: "Save",
            }
          : cleanupPaused && next.retention_days > 0
            ? {
                title: "Resume deleting older backup copies?",
                description: `Cleanup is paused now. Once saved, copies older than ${days(next.retention_days)} will be deleted. This can't be undone.`,
                confirmLabel: "Save",
              }
            : null
      }
    >
      {(editable) =>
        form.form ? (
          <FormField
            id="backups-retention"
            label="Keep copies for (days)"
            hint={`Older copies are deleted. 0 keeps every copy. At most ${SERVER_LIMITS.retentionDays}.`}
            error={error}
            className="sm:max-w-xs"
          >
            <Input
              id="backups-retention"
              type="number"
              inputMode="numeric"
              min={0}
              max={SERVER_LIMITS.retentionDays}
              step={1}
              disabled={!editable}
              aria-invalid={!!error}
              value={form.form.days}
              onChange={(e) => form.setForm({ days: e.target.value })}
            />
          </FormField>
        ) : null
      }
    </SectionShell>
  );
}
