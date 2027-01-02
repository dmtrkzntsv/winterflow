import { useState, type FormEvent } from "react";

import { AuthHeading } from "@/components/auth-screen";
import { Button } from "@/components/ui/button";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { ApiError } from "@/lib/api";
import { useRecovery } from "@/lib/instance";

const COMMAND = "sudo winterflow recovery-key";

// RecoverySignIn is the whole sign-in of a server connected to Winterflow
// cloud: one field for a recovery key, sent as it was typed (the server
// ignores case, spaces and dashes). The key goes nowhere else: not to
// storage, a URL or the console.
export function RecoverySignIn({ onSubmit }: { onSubmit: (key: string) => Promise<void> }) {
  const recovery = useRecovery();
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await onSubmit(key);
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "The server can't be reached. Try again in a moment.");
    } finally {
      setBusy(false);
    }
  };

  return (
    <form onSubmit={(e) => void submit(e)} className="flex h-full flex-col justify-center">
      <FieldGroup>
        <AuthHeading
          title="Sign in"
          subtitle={recovery?.serverName ? `to ${recovery.serverName}, with a recovery key` : "with a recovery key"}
        />
        <Field data-invalid={error ? true : undefined}>
          <FieldLabel htmlFor="recovery-key">Recovery key</FieldLabel>
          <Input
            id="recovery-key"
            name="recovery-key"
            value={key}
            onChange={(e) => setKey(e.target.value)}
            placeholder="WFR-…"
            autoComplete="off"
            autoCapitalize="characters"
            autoCorrect="off"
            spellCheck={false}
            autoFocus
            required
            className="font-mono"
            aria-invalid={error ? true : undefined}
            aria-describedby={error ? "recovery-key-error" : undefined}
          />
        </Field>
        <Field>
          <Button type="submit" disabled={busy} className="w-full">
            {busy ? "Signing in…" : "Sign in"}
          </Button>
        </Field>
        {error ? (
          <FieldDescription id="recovery-key-error" className="text-sm text-destructive" role="status" aria-live="assertive">
            {error}
          </FieldDescription>
        ) : null}
        {recovery && !recovery.usableKeys ? (
          <FieldDescription data-testid="no-keys" className="text-sm">
            This server has no recovery key. Make one in Winterflow cloud, or run{" "}
            <code className="font-mono text-foreground">{COMMAND}</code> on the server.
          </FieldDescription>
        ) : null}
      </FieldGroup>
    </form>
  );
}
