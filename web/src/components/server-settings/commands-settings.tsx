import { useEffect, useState } from "react";
import { toast } from "sonner";

import { ErrorText } from "@/components/error-text";
import { FormField } from "@/components/form-field";
import { Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { useNotifications } from "@/context/use-notifications";
import { EXEC_LIMITS, getSettings, updateSettings, type ExecSettings } from "@/lib/app-commands";

type Field = "timeout" | "output" | "perApp" | "perServer";
type Form = Record<Field, string>;

const MIB = 1 << 20;

// A shown number: at most a few decimals, no trailing zeros.
const num = (n: number, digits: number) => String(Number(n.toFixed(digits)));

function toForm(s: ExecSettings): Form {
  return {
    timeout: num(s.timeout_seconds / 60, 2),
    output: num(s.output_bytes / MIB, 4),
    perApp: String(s.per_app),
    perServer: String(s.per_server),
  };
}

// The fields: in the unit shown, the stored value from it, and its bounds
// (stored units).
const FIELDS: Record<
  Field,
  { label: string; unit: string; key: keyof ExecSettings; toStored: (v: number) => number; bounds: { min: number; max: number }; max: number; integer: boolean }
> = {
  timeout: {
    label: "Timeout",
    unit: "minutes",
    key: "timeout_seconds",
    toStored: (v) => Math.round(v * 60),
    bounds: EXEC_LIMITS.timeout,
    max: EXEC_LIMITS.timeout.max / 60,
    integer: false,
  },
  output: {
    label: "Output kept per run",
    unit: "MiB",
    key: "output_bytes",
    toStored: (v) => Math.round(v * MIB),
    bounds: EXEC_LIMITS.output,
    max: EXEC_LIMITS.output.max / MIB,
    integer: false,
  },
  perApp: { label: "Runs at a time per app", unit: "", key: "per_app", toStored: (v) => v, bounds: EXEC_LIMITS.perApp, max: EXEC_LIMITS.perApp.max, integer: true },
  perServer: {
    label: "Runs at a time on the server",
    unit: "",
    key: "per_server",
    toStored: (v) => v,
    bounds: EXEC_LIMITS.perServer,
    max: EXEC_LIMITS.perServer.max,
    integer: true,
  },
};

const HINTS: Record<Field, string> = {
  timeout: "A run is stopped after this long. At most 24 hours.",
  output: "Older output is dropped past this. 64 KiB to 64 MiB. Each app keeps its last 20 runs, so it can use about 20 times this on disk.",
  perApp: "1 to 50.",
  perServer: "1 to 50.",
};

// parseField reads a field: its stored value, or why it can't be saved.
// A field left as loaded keeps the stored value exactly (a hand-set 90 s
// is not rounded by a save of another field).
function parseField(f: Field, text: string, loaded: ExecSettings): { value: number } | { error: string } {
  const spec = FIELDS[f];
  if (text === toForm(loaded)[f]) return { value: loaded[spec.key] };
  const n = Number(text.trim());
  if (text.trim() === "" || !Number.isFinite(n)) return { error: "Enter a number." };
  if (spec.integer && !Number.isInteger(n)) return { error: "Enter a whole number." };
  const stored = spec.toStored(n);
  if (stored < spec.bounds.min) return { error: f === "output" ? "At least 64 KiB (0.0625 MiB)." : "Too small." };
  if (stored > spec.bounds.max) return { error: `At most ${spec.max}${spec.unit ? ` ${spec.unit}` : ""}.` };
  return { value: stored };
}

// CommandsSettings is Settings → Server's Commands section: the limits of
// app command runs, which the server's agent keeps. It shows the API's
// copy at once; a save goes to the agent (so needs the server online).
export function CommandsSettings({ serverId, online, canSave }: { serverId: string; online: boolean; canSave: boolean }) {
  const { waitFor } = useNotifications();
  const [loaded, setLoaded] = useState<ExecSettings | null>(null);
  const [updatedAt, setUpdatedAt] = useState<string | null>(null);
  const [form, setForm] = useState<Form | null>(null);
  const [loadError, setLoadError] = useState("");
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [warning, setWarning] = useState("");

  useEffect(() => {
    let live = true;
    getSettings(serverId).then(
      (s) => {
        if (!live) return;
        setLoaded(s.settings.exec);
        setForm(toForm(s.settings.exec));
        setUpdatedAt(s.updated_at);
      },
      (e) => {
        if (live) setLoadError(e instanceof Error ? e.message : "Couldn't read the settings");
      },
    );
    return () => {
      live = false;
    };
  }, [serverId]);

  const editable = online && canSave && !saving;
  const parsed = loaded && form ? (Object.keys(FIELDS) as Field[]).map((f) => [f, parseField(f, form[f], loaded)] as const) : [];
  const errors = Object.fromEntries(parsed.flatMap(([f, p]) => ("error" in p ? [[f, p.error]] : []))) as Partial<Record<Field, string>>;
  const changed = !!loaded && !!form && (Object.keys(FIELDS) as Field[]).some((f) => form[f] !== toForm(loaded)[f]);
  const canSubmit = editable && changed && Object.keys(errors).length === 0;

  const save = async () => {
    if (!canSubmit || !loaded) return;
    const values = Object.fromEntries(parsed.map(([f, p]) => [FIELDS[f].key, "value" in p ? p.value : loaded[FIELDS[f].key]])) as ExecSettings;
    setSaving(true);
    setSaveError("");
    try {
      const out = await updateSettings(waitFor, serverId, values);
      setLoaded(out.settings.exec);
      setForm(toForm(out.settings.exec));
      setUpdatedAt(new Date().toISOString());
      setWarning(out.warning ?? "");
      toast.success("Command settings saved");
    } catch (e) {
      setSaveError(e instanceof Error ? e.message : "Couldn't save the settings");
    } finally {
      setSaving(false);
    }
  };

  const status = [
    !online ? "Server is offline." : !canSave ? "Update the server's agent to change these." : "",
    updatedAt ? `As of ${new Date(updatedAt).toLocaleString()}.` : "The agent hasn't reported these yet: they are the defaults.",
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <Section title="Commands" description="Limits for commands run in this server's apps. A change applies to the next run.">
      {loadError ? (
        <ErrorText text={loadError} prefix="Couldn't read the settings: " />
      ) : !form || !loaded ? (
        <div className="flex justify-center py-4">
          <Spinner />
        </div>
      ) : (
        <form
          className="space-y-4 rounded-xl border bg-card p-4"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <p className="text-xs text-muted-foreground">{status}</p>
          <div className="grid gap-4 sm:grid-cols-2">
            {(Object.keys(FIELDS) as Field[]).map((f) => {
              const spec = FIELDS[f];
              const id = `exec-${f}`;
              return (
                <FormField key={f} id={id} label={spec.unit ? `${spec.label} (${spec.unit})` : spec.label} hint={HINTS[f]} error={errors[f]}>
                  <Input
                    id={id}
                    type="number"
                    inputMode={spec.integer ? "numeric" : "decimal"}
                    min={0}
                    max={spec.max}
                    step={spec.integer ? 1 : "any"}
                    disabled={!editable}
                    aria-invalid={!!errors[f]}
                    value={form[f]}
                    onChange={(e) => setForm({ ...form, [f]: e.target.value })}
                  />
                </FormField>
              );
            })}
          </div>
          {warning ? <p className="text-sm text-status-warn">{warning}</p> : null}
          {saveError ? <ErrorText text={saveError} prefix="Couldn't save: " alert /> : null}
          <div className="flex justify-end gap-2">
            {changed && !saving ? (
              <Button type="button" variant="ghost" onClick={() => setForm(toForm(loaded))}>
                Reset
              </Button>
            ) : null}
            <Button type="submit" disabled={!canSubmit}>
              {saving ? "Saving…" : "Save"}
            </Button>
          </div>
        </form>
      )}
    </Section>
  );
}
