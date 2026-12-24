import type { ReactNode } from "react";
import { ExternalLink } from "lucide-react";

import { AppPublication } from "@/components/cloudflare/app-publication";
import { CloudflareSettingsLink } from "@/components/cloudflare/settings-link";
import { TunnelHostnameField } from "@/components/cloudflare/tunnel-hostname-field";
import { FieldMessage } from "@/components/form-field";
import { useCloudflareAddresses } from "@/context/cloudflare-addresses";
import { useTunnelCheck } from "@/hooks/use-tunnel-check";
import { validHostname } from "@/lib/domains";
import { errorId } from "@/lib/field-errors";
import { TUNNEL } from "@/types/app-config";

type Props = {
  rowId: string;
  value: string;
  onChange: (value: string) => void;
  // blocked stands in for the fields (tunnelBlocked).
  blocked: "" | "account" | "loading" | "failed";
  error?: string;
  labelSuffix?: string;
  // target is where the address leads, remove takes the row away.
  target: ReactNode;
  remove?: ReactNode;
};

// TunnelAddress is an address reached through Cloudflare Tunnel: its name
// and domain, then where the saved address stands, or for one not saved yet
// whether it can be published.
export function TunnelAddress({ rowId, value, onChange, blocked, error, labelSuffix, target, remove }: Props) {
  const cf = useCloudflareAddresses();
  const saved = value !== "" && cf.saved.some((d) => d.via === TUNNEL && d.domain === value);
  const reason = useTunnelCheck(cf.serverId, cf.appId, value, !blocked && !saved && validHostname(value));
  const zones = cf.connection?.zones ?? [];
  const row = "flex flex-wrap items-center gap-2 sm:flex-nowrap";

  if (blocked) {
    return (
      <div className={row}>
        <p className="min-w-0 flex-1 text-sm text-muted-foreground">
          {blocked === "account" ? (
            <>
              No Cloudflare account is connected. <CloudflareSettingsLink>Connect an account</CloudflareSettingsLink>
            </>
          ) : blocked === "loading" ? (
            "Reading the Cloudflare domains…"
          ) : (
            <>
              Couldn't read the Cloudflare domains.{" "}
              <button
                type="button"
                className="inline-flex items-center underline underline-offset-4 max-sm:min-h-10"
                onClick={() => void cf.reload()}
              >
                Try again
              </button>
            </>
          )}
        </p>
        {remove}
      </div>
    );
  }

  const live = saved && cf.publications?.answer?.publications.some((p) => p.hostname === value && p.status === "live");
  const hintId = `${rowId}-hint`;
  const noDomain = cf.connection?.connected && !zones.some((z) => z.status === "active");
  const preview = !saved && !reason && !error && validHostname(value);
  const describedBy = [error ? errorId(rowId) : "", reason ? hintId : ""].filter(Boolean).join(" ") || undefined;
  return (
    <>
      <div className={row}>
        <TunnelHostnameField
          value={value}
          zones={zones}
          onChange={onChange}
          labelSuffix={labelSuffix}
          invalid={Boolean(error)}
          describedBy={describedBy}
          className="basis-full sm:flex-1 sm:basis-auto"
        />
        {target}
        {remove}
      </div>
      <FieldMessage id={rowId} message={error} className="mt-2" />
      {/* The server's refusal of a save may be the same sentence. */}
      {reason && reason !== error ? (
        <p id={hintId} className="mt-2 text-xs text-destructive [overflow-wrap:anywhere]">
          {reason}
        </p>
      ) : null}
      {preview ? (
        <p className="mt-2 text-xs text-muted-foreground [overflow-wrap:anywhere]">People will reach the app at https://{value}</p>
      ) : null}
      {noDomain ? (
        <p className="mt-2 text-xs text-muted-foreground">
          The Cloudflare account has no domain that is ready. <CloudflareSettingsLink />
        </p>
      ) : null}
      {saved && cf.publications ? <AppPublication hostname={value} read={cf.publications} className="mt-2" /> : null}
      {live ? (
        <a
          href={`https://${value}`}
          target="_blank"
          rel="noreferrer"
          className="mt-1.5 inline-flex max-w-full items-center gap-1 text-xs font-medium hover:underline max-sm:min-h-10"
        >
          <span className="[overflow-wrap:anywhere]">https://{value}</span>
          <ExternalLink className="size-3 shrink-0" aria-hidden />
        </a>
      ) : null}
    </>
  );
}
