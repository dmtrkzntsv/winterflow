import { useState } from "react";

import { FormField } from "@/components/form-field";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { envError, envRowError, nextRev, placeholders, SECRETS_IN_ARGV, withRows, type EnvRow } from "@/lib/run-env";

// RunValuesDialog asks, when Run is pressed, for every value a raw run
// still misses (missingRows): a {NAME} no row defines, as a secret unless
// unticked, and a secret row without its value. It only fills rows: onRun
// gets them, and the form starts the run. Render it outside the form (a
// portal's submit bubbles through React's tree).
export function RunValuesDialog({
  argv,
  rows,
  missing,
  onClose,
  onRun,
}: {
  argv: string[];
  // rows are the form's; missing the ones to ask for, in order.
  rows: EnvRow[];
  missing: EnvRow[];
  onClose: () => void;
  onRun: (filled: EnvRow[]) => void;
}) {
  const [fields, setFields] = useState(missing);
  const edit = (id: string, change: Partial<Pick<EnvRow, "value" | "secret">>) =>
    setFields((fs) => fs.map((f) => (f.id === id ? { ...f, ...change, rev: nextRev() } : f)));
  const isNew = (f: EnvRow) => !rows.some((r) => r.id === f.id);
  const merge = (filled: EnvRow[]) => withRows(rows, filled);
  const ready = (filled: EnvRow[]) => {
    const all = merge(filled);
    return filled.every((f) => envRowError(all, f) === "") && envError(all) === "";
  };
  const known = fields.filter((f) => !isNew(f));
  const total = envError(merge(fields));
  const inArgv = placeholders(argv);
  const formId = "run-values";
  return (
    <ResponsiveDialog
      open
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title="Enter values to run"
      description="A secret is encrypted here, and the run's record keeps only its name."
      // As typed: the {NAME}s stay in the command as they are.
      aside={
        fields.some(isNew) ? (
          <Button type="button" variant="ghost" className="sm:mr-auto" disabled={!ready(known)} onClick={() => onRun(known)}>
            Run as typed
          </Button>
        ) : undefined
      }
      footer={
        <>
          <Button type="button" variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" form={formId} disabled={!ready(fields)}>
            Run
          </Button>
        </>
      }
    >
      <form
        id={formId}
        className="grid gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (ready(fields)) onRun(fields);
        }}
      >
        {fields.map((f) => {
          const id = `${formId}-${f.id}`;
          return (
            <div key={f.id} className="space-y-1.5">
              <FormField id={id} label={<span className="font-mono break-all">{f.name}</span>}>
                <Input
                  id={id}
                  className="font-mono"
                  type={f.secret ? "password" : "text"}
                  autoComplete={f.secret ? "new-password" : "off"}
                  autoCapitalize="off"
                  spellCheck={false}
                  value={f.value}
                  onChange={(e) => edit(f.id, { value: e.target.value })}
                />
              </FormField>
              {isNew(f) ? (
                <div className="flex items-center gap-1.5">
                  <Checkbox
                    id={`${id}-secret`}
                    aria-label={`${f.name} is a secret`}
                    checked={f.secret}
                    onCheckedChange={(c) => edit(f.id, { secret: c === true })}
                  />
                  <Label htmlFor={`${id}-secret`} className="text-xs font-normal text-muted-foreground">
                    Secret
                  </Label>
                </div>
              ) : null}
            </div>
          );
        })}
        {fields.some((f) => f.secret && inArgv.includes(f.name)) ? <p className="text-xs text-status-warn">{SECRETS_IN_ARGV}</p> : null}
        {total ? <p className="text-xs text-destructive">{total}</p> : null}
      </form>
    </ResponsiveDialog>
  );
}
