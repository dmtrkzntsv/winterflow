import type { ReactNode } from "react";

import { TunnelAddress } from "@/components/cloudflare/tunnel-address";
import { FieldMessage } from "@/components/form-field";
import { NativeSelect } from "@/components/native-select";
import { Badge } from "@/components/ui/badge";
import { offersTunnel, useCloudflareAddresses } from "@/context/cloudflare-addresses";
import { invalidAttrs } from "@/lib/field-errors";
import { CHANGE_IN_CLOUD } from "@/lib/instance";
import { TUNNEL, type AddressVia } from "@/types/app-config";

type Props = {
  rowId: string;
  value: string;
  // name tells the row's choice apart from the others'.
  name: string;
  via: AddressVia;
  // savedVia is how the saved row is reached; undefined for a new one.
  savedVia?: AddressVia;
  onVia: (via: AddressVia) => void;
  onChange: (value: string) => void;
  error?: string;
  labelSuffix?: string;
  target: ReactNode;
  remove?: ReactNode;
  // ingress is the row's content while the server's ingress serves it (an
  // unboxed HostnameField); footer goes last in either case.
  ingress: ReactNode;
  footer?: ReactNode;
};

// AddressRow is one address of an app: how it is reached (asked only where
// there is a choice), then the fields that way needs.
export function AddressRow({ rowId, value, name, via, savedVia, onVia, onChange, error, labelSuffix, target, remove, ingress, footer }: Props) {
  const cf = useCloudflareAddresses();
  const viaId = `via-${rowId}`;
  // A saved Cloudflare address keeps its fields without an account: the app
  // stays editable while Cloudflare is not connected.
  const blocked =
    via !== TUNNEL || savedVia === TUNNEL
      ? ""
      : cf.connection
        ? cf.connection.connected
          ? ""
          : "account"
        : cf.error
          ? "failed"
          : "loading";
  const message = via === TUNNEL && error && value === "" ? "Choose a domain." : error;
  const refused = blocked && error ? "Connect a Cloudflare account, or choose this server's ingress." : undefined;
  return (
    <div className="rounded-md border p-3">
      {offersTunnel(cf, via, savedVia !== undefined) ? (
        <div className="mb-2">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <label htmlFor={viaId} className="text-xs text-muted-foreground">
              Reached through <span className="sr-only">for {name}</span>
            </label>
            <NativeSelect
              id={viaId}
              value={via}
              {...invalidAttrs(viaId, refused, "w-auto max-sm:h-10")}
              onChange={(e) => onVia(e.target.value === TUNNEL ? TUNNEL : "")}
            >
              <option value="">This server's ingress</option>
              <option value={TUNNEL}>Cloudflare Tunnel</option>
            </NativeSelect>
          </div>
          <FieldMessage id={viaId} message={refused} className="mt-2" />
        </div>
      ) : null}
      {via === TUNNEL ? (
        <TunnelAddress
          rowId={rowId}
          value={value}
          onChange={onChange}
          blocked={blocked}
          error={message}
          labelSuffix={labelSuffix}
          target={target}
          remove={remove}
        />
      ) : (
        ingress
      )}
      {footer}
    </div>
  );
}

// CloudAddress is a saved Cloudflare address on a connected server: the cloud
// publishes it, and a save that moves it or leaves it out is refused.
export function CloudAddress({ host, target }: { host: string; target: string }) {
  return (
    <div className="space-y-1 rounded-md border p-3">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
        <span className="min-w-0 font-medium [overflow-wrap:anywhere]">{host}</span>
        <Badge variant="secondary">Cloudflare Tunnel</Badge>
        {target ? <code className="text-xs text-muted-foreground">{target}</code> : null}
      </div>
      <p className="text-xs text-muted-foreground">{CHANGE_IN_CLOUD}</p>
    </div>
  );
}
