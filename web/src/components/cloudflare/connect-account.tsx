import { useEffect, useRef, useState, type FormEvent } from "react";
import { ExternalLink } from "lucide-react";

import { AccountChoice } from "@/components/cloudflare/account-choice";
import { ConnectForm, type ConnectFormProps } from "@/components/cloudflare/connect-form";
import { InlineError } from "@/components/inline-error";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import type { CloudflareReturn } from "@/hooks/use-cloudflare-return";
import { startSignIn } from "@/lib/cloudflare";
import { leaveTo } from "@/lib/leave";

// ConnectAccount offers the ways to connect an account: allowing access at
// Cloudflare where that is set up (oauth), else, or when asked for, an API
// token. back is a sign-in the page was opened with: it is finished here.
export function ConnectAccount({ oauth, back, ...form }: ConnectFormProps & { oauth: boolean; back: CloudflareReturn }) {
  const [byToken, setByToken] = useState(false);
  const [busy, setBusy] = useState(false);
  // moved: the button that had the focus made way for another form.
  const [moved, setMoved] = useState(false);
  const { onBusyChange } = form;
  if (back.phase === "back" || (back.phase === "checking" && back.accounts.length === 0)) {
    return (
      <p className="flex items-center gap-2 text-sm">
        <Spinner className="size-4" aria-hidden />
        Checking the account…
      </p>
    );
  }
  if (back.phase !== "") {
    return (
      <ChooseAccount
        back={back}
        onAgain={() => {
          setMoved(true);
          back.clear();
        }}
      />
    );
  }
  if (!oauth || byToken) {
    return (
      <div className="space-y-5">
        {!oauth && back.error ? <InlineError icon>{back.error}</InlineError> : null}
        <ConnectForm
          {...form}
          focus={moved}
          onBusyChange={(b) => {
            setBusy(b);
            onBusyChange?.(b);
          }}
        />
        {oauth ? (
          <Button type="button" variant="link" className="h-auto p-0" disabled={busy} onClick={() => setByToken(false)}>
            Connect with Cloudflare instead
          </Button>
        ) : null}
      </div>
    );
  }
  return (
    <SignIn
      error={back.error}
      onToken={() => {
        back.clear();
        setMoved(true);
        setByToken(true);
      }}
      onCancel={form.onCancel}
      onBusyChange={onBusyChange}
      focus={moved}
    />
  );
}

function ChooseAccount({ back, onAgain }: { back: CloudflareReturn; onAgain: () => void }) {
  const [accountId, setAccountId] = useState("");
  // tried is the account back.error is about.
  const [tried, setTried] = useState("");
  const busy = back.phase === "checking";
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!accountId) return;
    setTried(accountId);
    void back.connect(accountId);
  };
  return (
    <form onSubmit={submit} className="space-y-5" noValidate>
      <AccountChoice
        accounts={back.accounts}
        value={accountId}
        onChange={setAccountId}
        error={accountId === tried ? back.error : ""}
        disabled={busy}
      />
      <div className="flex flex-wrap gap-2">
        <Button type="submit" disabled={busy || !accountId}>
          {busy ? <Spinner className="size-4" aria-hidden /> : null}
          {busy ? "Checking the account…" : "Connect"}
        </Button>
        <Button type="button" variant="outline" disabled={busy} onClick={onAgain}>
          Start again
        </Button>
      </div>
    </form>
  );
}

type SignInProps = Pick<ConnectFormProps, "onCancel" | "onBusyChange"> & { error: string; onToken: () => void; focus: boolean };

function SignIn({ error: before, onToken, onCancel, onBusyChange, focus }: SignInProps) {
  const button = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (focus) button.current?.focus();
  }, [focus]);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState("");
  const error = failed || before;

  // Back from Cloudflare with the browser's button, the page may be as it was
  // left.
  useEffect(() => {
    const shown = (e: PageTransitionEvent) => {
      if (e.persisted) setBusy(false);
    };
    window.addEventListener("pageshow", shown);
    return () => window.removeEventListener("pageshow", shown);
  }, []);

  const go = async () => {
    setBusy(true);
    onBusyChange?.(true);
    setFailed("");
    try {
      leaveTo(await startSignIn());
    } catch (e) {
      setFailed(e instanceof Error && e.message ? e.message : "Couldn't open Cloudflare. Try again.");
      setBusy(false);
    } finally {
      onBusyChange?.(false);
    }
  };

  return (
    <div className="space-y-5">
      <p className="text-sm">
        Cloudflare asks you to allow Winterflow to manage tunnels and DNS records.
        {/* The dialog, which can be cancelled, names the account itself. */}
        {onCancel ? null : " Choose the account that has your domains."}
      </p>
      {error && !busy ? <InlineError icon>{error}</InlineError> : null}
      <div className="flex flex-wrap gap-2">
        <Button ref={button} type="button" disabled={busy} onClick={() => void go()}>
          {busy ? <Spinner className="size-4" aria-hidden /> : <ExternalLink className="size-4" aria-hidden />}
          {busy ? "Opening Cloudflare…" : "Connect with Cloudflare"}
        </Button>
        {onCancel ? (
          <Button type="button" variant="outline" disabled={busy} onClick={onCancel}>
            Cancel
          </Button>
        ) : null}
      </div>
      <Button type="button" variant="link" className="h-auto p-0" disabled={busy} onClick={onToken}>
        Use an API token instead
      </Button>
    </div>
  );
}
