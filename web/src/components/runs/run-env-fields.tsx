import { Plus, X } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { envError, envRowError, MAX_ENV_ROWS, newEnvRow, nextRev, SECRET_MISSING, type EnvRow } from "@/lib/run-env";

// RunEnvFields edits a raw run's variables: name, value, a Secret switch
// (the value masked, never offered for autofill) and remove. Every edit
// gives the row a new rev. Keys are the rows' ids, never a value.
export function RunEnvFields({
  idPrefix,
  rows,
  onChange,
  disabled,
}: {
  idPrefix: string;
  rows: EnvRow[];
  onChange: (rows: EnvRow[]) => void;
  disabled?: boolean;
}) {
  const edit = (id: string, change: Partial<Omit<EnvRow, "id" | "rev">>) =>
    onChange(rows.map((r) => (r.id === id ? { ...r, ...change, cleared: false, rev: nextRev() } : r)));
  const total = envError(rows);
  return (
    <div className="space-y-2">
      {rows.length > 0 ? (
        <ul aria-label="Variables" className="space-y-2">
          {rows.map((row) => {
            // A secret the form cleared after a start is asked for again
            // quietly, until the row is touched.
            const quiet = row.cleared && envRowError(rows, row) === SECRET_MISSING;
            const error = quiet ? "" : envRowError(rows, row);
            const errorId = `${idPrefix}-${row.id}-error`;
            return (
              <li key={row.id} className="space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <Input
                    aria-label="Variable name"
                    className="w-full font-mono sm:w-48"
                    placeholder="NAME"
                    autoComplete="off"
                    autoCapitalize="characters"
                    spellCheck={false}
                    disabled={disabled}
                    aria-invalid={!!error}
                    aria-describedby={error || quiet ? errorId : undefined}
                    value={row.name}
                    onChange={(e) => edit(row.id, { name: e.target.value })}
                  />
                  <Input
                    aria-label="Variable value"
                    className="min-w-0 flex-1 basis-40 font-mono"
                    type={row.secret ? "password" : "text"}
                    autoComplete={row.secret ? "new-password" : "off"}
                    autoCapitalize="off"
                    spellCheck={false}
                    disabled={disabled}
                    value={row.value}
                    onChange={(e) => edit(row.id, { value: e.target.value })}
                  />
                  {/* The switch and remove wrap together, never apart. */}
                  <div className="flex shrink-0 items-center gap-1.5">
                    <Switch
                      id={`${idPrefix}-${row.id}-secret`}
                      aria-label="Secret"
                      checked={row.secret}
                      disabled={disabled}
                      onCheckedChange={(secret) => edit(row.id, { secret })}
                    />
                    <Label htmlFor={`${idPrefix}-${row.id}-secret`} className="text-xs font-normal text-muted-foreground">
                      Secret
                    </Label>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      disabled={disabled}
                      aria-label={`Remove ${row.name || "variable"}`}
                      onClick={() => onChange(rows.filter((r) => r.id !== row.id))}
                    >
                      <X className="size-4" />
                    </Button>
                  </div>
                </div>
                {error ? (
                  <p id={errorId} className="text-xs text-destructive">
                    {error}
                  </p>
                ) : quiet ? (
                  <p id={errorId} className="text-xs text-muted-foreground">
                    Enter the secret's value again to run.
                  </p>
                ) : null}
              </li>
            );
          })}
        </ul>
      ) : null}
      {total ? <p className="text-xs text-destructive">{total}</p> : null}
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={disabled || rows.length >= MAX_ENV_ROWS}
        onClick={() => onChange([...rows, newEnvRow()])}
      >
        <Plus className="size-4" />
        Add variable
      </Button>
    </div>
  );
}
