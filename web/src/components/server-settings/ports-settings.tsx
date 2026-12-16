import { FormField } from "@/components/form-field";
import { SectionShell } from "@/components/server-settings/section-form";
import { parseNumber, useSectionForm, type SectionProps } from "@/components/server-settings/section-state";
import { Input } from "@/components/ui/input";
import { SERVER_LIMITS, type PortSettings } from "@/lib/server-settings";

type Form = { low: string; high: string };

const toForm = (s: PortSettings): Form => ({ low: String(s.low), high: String(s.high) });

// PortsSettings is the range the host ports of apps' exposed ports come
// from. Apps keep the ports they have.
export function PortsSettings(props: SectionProps) {
  const form = useSectionForm<PortSettings, Form>("ports", props.state, toForm);
  const bounds = SERVER_LIMITS.port;
  const low = form.form ? parseNumber(form.form.low, bounds) : null;
  const high = form.form ? parseNumber(form.form.high, bounds) : null;
  const lowError = low && "error" in low ? low.error : undefined;
  let highError = high && "error" in high ? high.error : undefined;
  if (!highError && !lowError && low && high && "value" in low && "value" in high && high.value < low.value) {
    highError = "Must not be below the first port.";
  }
  const fields = [
    { key: "low" as const, label: "First port", error: lowError },
    { key: "high" as const, label: "Last port", error: highError },
  ];

  return (
    <SectionShell
      title="App ports"
      description="Ports on the server that apps' exposed ports are given from. A change applies to the next port given out; apps keep the ports they have."
      section="ports"
      props={props}
      form={form}
      successText="App port settings saved"
      build={() =>
        low && high && "value" in low && "value" in high && !highError ? { low: low.value, high: high.value } : null
      }
    >
      {(editable) =>
        form.form ? (
          <div className="grid gap-4 sm:grid-cols-2">
            {fields.map((f) => (
              <FormField key={f.key} id={`ports-${f.key}`} label={f.label} hint={`${bounds.min} to ${bounds.max}.`} error={f.error} className="content-start">
                <Input
                  id={`ports-${f.key}`}
                  type="number"
                  inputMode="numeric"
                  min={bounds.min}
                  max={bounds.max}
                  step={1}
                  disabled={!editable}
                  aria-invalid={!!f.error}
                  value={form.form?.[f.key] ?? ""}
                  onChange={(e) => form.form && form.setForm({ ...form.form, [f.key]: e.target.value })}
                />
              </FormField>
            ))}
          </div>
        ) : null
      }
    </SectionShell>
  );
}
