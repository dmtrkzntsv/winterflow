import { FormField } from "@/components/form-field";
import { SectionShell, SwitchField } from "@/components/server-settings/section-form";
import { parseNumber, useSectionForm, type SectionProps } from "@/components/server-settings/section-state";
import { Input } from "@/components/ui/input";
import { SERVER_LIMITS, type MonitoringSettings } from "@/lib/server-settings";

type Form = { enabled: boolean; interval: string };

const toForm = (s: MonitoringSettings): Form => ({ enabled: s.enabled, interval: String(s.disk_interval_minutes) });

// MonitoringSettingsSection switches the server's metrics and sets how often its
// disk usage is scanned. Both apply at once.
export function MonitoringSettingsSection(props: SectionProps) {
  const form = useSectionForm<MonitoringSettings, Form>("monitoring", props.state, toForm);
  const { min, max } = SERVER_LIMITS.diskInterval;
  const parsed = form.form ? parseNumber(form.form.interval, { min, max, allowZero: true }) : null;
  const error = parsed && "error" in parsed ? parsed.error : undefined;
  const now = props.state.answer?.monitoring;

  return (
    <SectionShell
      title="Monitoring"
      description="The charts on the Monitoring page and the alerts that use them. A change applies at once."
      section="monitoring"
      props={props}
      form={form}
      successText="Monitoring settings saved"
      build={() =>
        form.form && parsed && "value" in parsed ? { enabled: form.form.enabled, disk_interval_minutes: parsed.value } : null
      }
      extraStatus={
        now ? (
          <p className="text-xs text-muted-foreground">
            {`Right now metrics are ${now.metrics ? "collected" : "not collected"} and disk usage is ${now.disk_scan ? "scanned" : "not scanned"}.`}
          </p>
        ) : null
      }
    >
      {(editable) =>
        form.form ? (
          <div className="space-y-4">
            <SwitchField
              id="monitoring-enabled"
              label="Collect metrics"
              hint="CPU, memory, disk and network use of the server and its apps, every minute. When off, the charts keep their history."
              checked={form.form.enabled}
              disabled={!editable}
              onChange={(on) => form.form && form.setForm({ ...form.form, enabled: on })}
            />
            <FormField
              id="monitoring-disk"
              label="Scan disk usage every (minutes)"
              hint={`How much space each app and volume takes. 0 turns the scan off; otherwise ${min} to ${max}.`}
              error={error}
              className="sm:max-w-xs"
            >
              <Input
                id="monitoring-disk"
                type="number"
                inputMode="numeric"
                min={0}
                max={max}
                step={1}
                disabled={!editable}
                aria-invalid={!!error}
                value={form.form.interval}
                onChange={(e) => form.form && form.setForm({ ...form.form, interval: e.target.value })}
              />
            </FormField>
          </div>
        ) : null
      }
    </SectionShell>
  );
}
