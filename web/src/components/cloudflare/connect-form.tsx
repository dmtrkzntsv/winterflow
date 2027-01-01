import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { ExternalLink, Info } from "lucide-react";
import { toast } from "sonner";

import { AccountChoice } from "@/components/cloudflare/account-choice";
import { FormField } from "@/components/form-field";
import { Button } from "@/components/ui/button";
import { PasswordInput } from "@/components/ui/password-input";
import { Spinner } from "@/components/ui/spinner";
import { CLOUDFLARE_PERMISSIONS, CLOUDFLARE_TOKENS_URL, connectAccount, type CloudflareAccount } from "@/lib/cloudflare";
import { invalidAttrs } from "@/lib/field-errors";
import { cn } from "@/lib/utils";

// SecurityNote says how far a connected account reaches.
export function SecurityNote({ className }: { className?: string }) {
  return (
    <div role="note" className={cn("flex items-start gap-2 rounded-xl border bg-muted/30 px-4 py-2.5 text-sm", className)}>
      <Info className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden />
      <div className="space-y-1">
        <p className="font-medium">Protect your Cloudflare account</p>
        <p className="text-muted-foreground">
          Whoever controls it can reach any port on your servers and other devices on their network, such as a router. Use a strong
          password and two-factor sign-in.
        </p>
      </div>
    </div>
  );
}

export type ConnectFormProps = {
  // submitLabel names the action: "Connect", or "Replace token".
  submitLabel: string;
  // onConnected runs once the account is connected and the token is cleared.
  onConnected: () => void | Promise<void>;
  onCancel?: () => void;
  // onBusyChange says when the token is being checked, or Cloudflare being
  // opened: a dialog around the form must not close meanwhile.
  onBusyChange?: (busy: boolean) => void;
};

// ConnectForm takes a Cloudflare API token: how to make one, the token
// field and, when the token sees several accounts, which one to connect.
// The token lives in this component's state only, until it is accepted.
// focus moves the focus to the field when the form appears.
export function ConnectForm({ submitLabel, onConnected, onCancel, onBusyChange, focus }: ConnectFormProps & { focus?: boolean }) {
  const id = useId();
  const tokenId = `${id}-token`;
  const [token, setToken] = useState("");
  const [accounts, setAccounts] = useState<CloudflareAccount[]>([]);
  const [accountId, setAccountId] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const tokenField = useRef<HTMLInputElement>(null);
  const choosing = accounts.length > 0;
  useEffect(() => {
    if (focus) tokenField.current?.focus();
  }, [focus]);

  // useAnother goes back to the token field.
  const useAnother = () => {
    setToken("");
    setAccounts([]);
    setAccountId("");
    setError("");
    requestAnimationFrame(() => tokenField.current?.focus());
  };

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    const value = token.trim();
    if (!value) {
      setError("Paste the API token.");
      tokenField.current?.focus();
      return;
    }
    setBusy(true);
    onBusyChange?.(true);
    setError("");
    try {
      const several = await connectAccount(value, accountId || undefined);
      if (several.length > 0) {
        setAccounts(several);
        setAccountId("");
        return;
      }
      setToken("");
      setAccounts([]);
      setAccountId("");
      toast.success("Cloudflare connected");
      await onConnected();
    } catch (err) {
      setError(err instanceof Error && err.message ? err.message : "Couldn't connect. Try again.");
      // The field was read-only, not disabled, so it can take the focus now.
      if (!choosing) tokenField.current?.focus();
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  };

  return (
    <form onSubmit={(e) => void submit(e)} className="space-y-5" noValidate>
      {choosing ? (
        <AccountChoice
          accounts={accounts}
          value={accountId}
          onChange={(v) => {
            setAccountId(v);
            setError("");
          }}
          error={error}
          disabled={busy}
        />
      ) : (
        <>
          <div className="space-y-2 text-sm">
            <p>
              Open{" "}
              <a
                href={CLOUDFLARE_TOKENS_URL}
                target="_blank"
                rel="noreferrer"
                className="inline-flex items-center gap-1 font-medium underline underline-offset-4"
              >
                Cloudflare's token page
                <ExternalLink className="size-3.5" aria-hidden />
              </a>
              , choose Create Token, then Create Custom Token, and add these permissions:
            </p>
            <ul aria-label="Permissions to add" className="space-y-1 rounded-md border bg-muted/30 px-3 py-2 font-mono text-xs">
              {CLOUDFLARE_PERMISSIONS.map((p) => (
                <li key={p}>{p}</li>
              ))}
            </ul>
            <p className="text-muted-foreground">
              Cloudflare calls a domain a zone. Limit the token to the domains you want to publish on.
            </p>
          </div>
          <FormField
            id={tokenId}
            label="API token"
            error={error}
            hint="Stored encrypted. Winterflow never shows it again or sends it to your app servers."
          >
            <PasswordInput
              ref={tokenField}
              id={tokenId}
              value={token}
              readOnly={busy}
              autoComplete="new-password"
              spellCheck={false}
              toggleLabel="Show token"
              hideLabel="Hide token"
              onChange={(e) => {
                setToken(e.target.value);
                setError("");
              }}
              {...invalidAttrs(tokenId, error || undefined, "font-mono max-sm:h-10")}
            />
          </FormField>
        </>
      )}
      <div className="flex flex-wrap gap-2">
        <Button type="submit" disabled={busy || (choosing && !accountId)}>
          {busy ? <Spinner className="size-4" aria-hidden /> : null}
          {busy ? "Checking the token…" : submitLabel}
        </Button>
        {choosing ? (
          <Button type="button" variant="outline" disabled={busy} onClick={useAnother}>
            Use another token
          </Button>
        ) : null}
        {onCancel ? (
          <Button type="button" variant="outline" disabled={busy} onClick={onCancel}>
            Cancel
          </Button>
        ) : null}
      </div>
    </form>
  );
}
