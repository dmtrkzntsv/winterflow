import { useState } from "react";
import { toast } from "sonner";

import { Disclosure } from "@/components/disclosure";
import { FormField } from "@/components/form-field";
import { SectionShell, SwitchField } from "@/components/server-settings/section-form";
import { ANSWER_LOST, parseNumber, useSectionForm, useStillHere, type SectionProps } from "@/components/server-settings/section-state";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { useNotifications } from "@/context/use-notifications";
import { answerLost, SERVER_LIMITS, updateSettings, type IngressSettings, type Problem } from "@/lib/server-settings";

type Form = { enabled: boolean; email: string; rps: string; burst: string; proxies: string };

const toForm = (s: IngressSettings): Form => ({
  enabled: s.enabled,
  email: s.acme_email,
  rps: String(s.rate_limit_rps),
  burst: String(s.rate_limit_burst),
  proxies: (s.trusted_proxies ?? []).join("\n"),
});

// RETRY_PROBLEMS are the problems a save of the stored settings retries:
// the proxy didn't start, or a reload was refused.
const RETRY_PROBLEMS = new Set(["ingress.running", "ingress.reload"]);

// An address or a range (CIDR), roughly; the agent checks it exactly.
const PROXY_RE = /^[0-9A-Fa-f:.]+(\/\d{1,3})?$/;

function emailError(email: string): string | undefined {
  if (email === "") return undefined;
  if (/[{}]/.test(email)) return "Can't contain { or }.";
  if (new TextEncoder().encode(email).length > SERVER_LIMITS.acmeEmailBytes) {
    return `Too long: an address can have at most ${SERVER_LIMITS.acmeEmailBytes} bytes, and some letters take more than one.`;
  }
  if (!/^[^\s@]+@[^\s@]+$/.test(email)) return "Enter one address, like name@example.com.";
  return undefined;
}

function proxiesOf(text: string): string[] {
  return text
    .split(/[\s,]+/)
    .map((p) => p.trim())
    .filter(Boolean);
}

function proxiesError(list: string[]): string | undefined {
  if (list.length > SERVER_LIMITS.trustedProxies) return `At most ${SERVER_LIMITS.trustedProxies} entries.`;
  const bad = list.find((p) => !PROXY_RE.test(p));
  return bad ? `${bad} is not an address or a range like 10.0.0.0/8.` : undefined;
}

// IngressSettingsSection is the top of the Domains page: the built-in web
// server that routes each domain to its app. Turning it off asks first.
export function IngressSettingsSection(props: SectionProps) {
  const { serverId, state, online, supported } = props;
  const { waitFor } = useNotifications();
  const form = useSectionForm<IngressSettings, Form>("ingress", state, toForm);
  const [retrying, setRetrying] = useState(false);
  const [retryLost, setRetryLost] = useState(false);
  const stillHere = useStillHere(serverId);
  const f = form.form;
  const rps = f ? parseNumber(f.rps, { min: 0, max: SERVER_LIMITS.rateLimitRps, integer: false }) : null;
  const burst = f ? parseNumber(f.burst, SERVER_LIMITS.rateLimitBurst) : null;
  const proxies = f ? proxiesOf(f.proxies) : [];
  const errors = {
    email: f ? emailError(f.email.trim()) : undefined,
    rps: rps && "error" in rps ? rps.error : undefined,
    burst: burst && "error" in burst ? burst.error : undefined,
    proxies: f ? proxiesError(proxies) : undefined,
  };
  const valid = !errors.email && !errors.rps && !errors.burst && !errors.proxies;
  const status = state.answer?.ingress;
  const stored = form.stored;

  // retry saves the stored ingress unchanged, which starts or reloads the
  // proxy again. Whatever fails, the settings are read again: a refusal may
  // mean they changed meanwhile.
  const retry = async () => {
    const s = state.answer?.settings.ingress;
    if (!s || !state.answer || retrying) return;
    const id = serverId;
    // The stored section key by key: a save refuses keys it doesn't know.
    const ingress = {
      enabled: s.enabled,
      acme_email: s.acme_email,
      rate_limit_rps: s.rate_limit_rps,
      rate_limit_burst: s.rate_limit_burst,
      trusted_proxies: s.trusted_proxies ?? [],
    };
    setRetrying(true);
    setRetryLost(false);
    try {
      const out = await updateSettings(waitFor, id, { ingress }, state.answer.bases);
      if (stillHere(id)) state.accept(out);
    } catch (e) {
      if (!stillHere(id)) return;
      void state.reload();
      if (answerLost(e)) setRetryLost(true);
      else toast.error("Couldn't try again", { description: e instanceof Error ? e.message : undefined });
    } finally {
      setRetrying(false);
    }
  };

  const problemAction = (p: Problem, saving: boolean) =>
    RETRY_PROBLEMS.has(p.id) && supported && online && stored ? (
      <Button type="button" size="sm" variant="outline" disabled={retrying || saving} onClick={() => void retry()}>
        {retrying ? "Trying…" : "Try again"}
      </Button>
    ) : null;

  return (
    <SectionShell
      title="Ingress"
      description="The built-in web server that sends each domain to its app and gets HTTPS certificates."
      section="ingress"
      props={props}
      form={form}
      successText="Ingress settings saved"
      problemAction={problemAction}
      busy={retrying}
      onSaveStart={() => setRetryLost(false)}
      build={() =>
        f && valid && rps && burst && "value" in rps && "value" in burst
          ? {
              enabled: f.enabled,
              acme_email: f.email.trim(),
              rate_limit_rps: rps.value,
              rate_limit_burst: burst.value,
              trusted_proxies: proxies,
            }
          : null
      }
      confirm={(next, current) =>
        current.enabled && !next.enabled
          ? {
              title: "Turn off ingress?",
              description: "Every domain on this server stops working until you turn it on again.",
              confirmLabel: "Turn off",
            }
          : null
      }
      extraStatus={
        <>
          {stored && !stored.enabled ? (
            <p className="text-sm text-muted-foreground">
              Ingress is off. Turn it on to give apps addresses like app.example.com, with HTTPS certificates from Let's
              Encrypt.
            </p>
          ) : null}
          {retryLost ? <p className="text-sm text-status-warn">{ANSWER_LOST}</p> : null}
        </>
      }
    >
      {(editable) =>
        f ? (
          <div className="space-y-4">
            <SwitchField
              id="ingress-enabled"
              label="Use ingress"
              hint={
                status
                  ? `Uses port ${status.http_port} for HTTP and ${status.https_port} for HTTPS. The ports are set in the server's environment.`
                  : undefined
              }
              checked={f.enabled}
              disabled={!editable}
              onChange={(on) => form.setForm({ ...f, enabled: on })}
            />
            <FormField
              id="ingress-email"
              label="Let's Encrypt email"
              hint="Optional. Let's Encrypt writes to it about certificates that are about to run out."
              error={errors.email}
              className="sm:max-w-md"
            >
              <Input
                id="ingress-email"
                type="email"
                autoComplete="email"
                placeholder="name@example.com"
                disabled={!editable}
                aria-invalid={!!errors.email}
                value={f.email}
                onChange={(e) => form.setForm({ ...f, email: e.target.value })}
              />
            </FormField>
            <Disclosure label="Advanced">
              <div className="grid gap-4 sm:grid-cols-2">
                <FormField
                  id="ingress-rps"
                  label="Requests per second per visitor"
                  hint={`0 means no limit. At most ${SERVER_LIMITS.rateLimitRps}.`}
                  error={errors.rps}
                  className="content-start"
                >
                  <Input
                    id="ingress-rps"
                    type="number"
                    inputMode="decimal"
                    min={0}
                    max={SERVER_LIMITS.rateLimitRps}
                    step="any"
                    disabled={!editable}
                    aria-invalid={!!errors.rps}
                    value={f.rps}
                    onChange={(e) => form.setForm({ ...f, rps: e.target.value })}
                  />
                </FormField>
                <FormField
                  id="ingress-burst"
                  label="Burst"
                  hint="How many requests a visitor may make at once before the limit applies."
                  error={errors.burst}
                  className="content-start"
                >
                  <Input
                    id="ingress-burst"
                    type="number"
                    inputMode="numeric"
                    min={SERVER_LIMITS.rateLimitBurst.min}
                    max={SERVER_LIMITS.rateLimitBurst.max}
                    step={1}
                    disabled={!editable}
                    aria-invalid={!!errors.burst}
                    value={f.burst}
                    onChange={(e) => form.setForm({ ...f, burst: e.target.value })}
                  />
                </FormField>
              </div>
              <FormField
                id="ingress-proxies"
                label="Trusted proxies"
                hint={`Addresses or ranges of proxies in front of this server, such as a tunnel, whose visitor addresses are believed. One per line, at most ${SERVER_LIMITS.trustedProxies}.`}
                error={errors.proxies}
              >
                <Textarea
                  id="ingress-proxies"
                  rows={3}
                  spellCheck={false}
                  className="font-mono text-xs"
                  placeholder={"10.0.0.0/8\n2001:db8::1"}
                  disabled={!editable}
                  aria-invalid={!!errors.proxies}
                  value={f.proxies}
                  onChange={(e) => form.setForm({ ...f, proxies: e.target.value })}
                />
              </FormField>
            </Disclosure>
          </div>
        ) : null
      }
    </SectionShell>
  );
}
