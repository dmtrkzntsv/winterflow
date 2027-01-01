import { useState } from "react";

import { NativeSelect } from "@/components/native-select";
import { Input } from "@/components/ui/input";
import type { CloudflareZone } from "@/lib/cloudflare";
import { isUnder, joinHostname, nameUnder, splitHostname } from "@/lib/tunnel-hostname";
import { cn } from "@/lib/utils";

type Props = {
  value: string;
  zones: readonly CloudflareZone[];
  onChange: (value: string) => void;
  // labelSuffix tells several fields apart ("Name for app:8080").
  labelSuffix?: string;
  invalid?: boolean;
  describedBy?: string;
  className?: string;
};

// typedHost is what was typed or pasted, without the scheme and the final
// slash of an address copied from the browser. "https:/" stays while the
// scheme is typed by hand.
function typedHost(text: string): string {
  return text
    .trim()
    .toLowerCase()
    .replace(/^https?:\/\//, "")
    .replace(/([^:/])\/$/, "$1");
}

// TunnelHostnameField edits a hostname as a name and one of the account's
// domains. It stays "" until something is typed or chosen: an empty name
// with a chosen domain is the domain itself, which nobody should publish by
// leaving the field alone. A hostname on no listed domain is plain text.
// The https:// in front says how people open it; it is not part of the value.
export function TunnelHostnameField({ value, zones, onChange, labelSuffix = "", invalid = false, describedBy, className }: Props) {
  // picked is the domain in use; a name that happens to spell the start of
  // another domain must not switch to that one while it is typed. auto: it
  // came with the typed name, so it goes with it too.
  const [picked, setPicked] = useState({ zone: "", auto: false });
  // inText: the plain text field has the focus, so it must not be swapped.
  const [inText, setInText] = useState(false);
  const active = zones.filter((z) => z.status === "active");

  const parts =
    value === ""
      ? { name: "", zone: "" }
      : picked.zone && isUnder(value, picked.zone)
        ? { name: nameUnder(value, picked.zone), zone: picked.zone }
        : splitHostname(value, active);
  const asText = inText || parts === null || active.length === 0;

  const typeName = (typed: string) => {
    const name = typedHost(typed);
    const whole = splitHostname(name, active);
    if (whole) {
      setPicked({ zone: whole.zone, auto: false });
      onChange(name);
      return;
    }
    const chosen = parts?.zone ?? "";
    const auto = chosen === "" || (picked.zone === chosen && picked.auto);
    const zone = chosen || active[0].name;
    setPicked({ zone, auto });
    onChange(name === "" && auto ? "" : joinHostname(name, zone));
  };

  const pickZone = (zone: string) => {
    if (!zone) return;
    const labels = value.split(".");
    const name = parts ? parts.name : labels.length > 2 ? labels[0] : "";
    setPicked({ zone, auto: false });
    onChange(joinHostname(name, zone));
  };

  // Of a blank address it is the domain that is missing.
  const inDomain = invalid && value === "" && !asText;
  const problem = (here: boolean, described: boolean, className: string) => ({
    "aria-invalid": here,
    "aria-describedby": described ? describedBy : undefined,
    className: cn(className, here && "border-destructive focus-visible:ring-destructive"),
  });
  const field = problem(invalid && !inDomain, !inDomain, "min-w-0 flex-1 font-mono");
  return (
    <div className={cn("flex min-w-0 items-center gap-1.5", className)}>
      <span aria-hidden className="shrink-0 font-mono text-sm text-muted-foreground max-sm:hidden">
        https://
      </span>
      {asText ? (
        <Input
          key="text"
          value={value}
          placeholder="blog.example.com"
          aria-label={`Hostname${labelSuffix}`}
          {...field}
          onFocus={() => setInText(true)}
          onBlur={() => setInText(false)}
          onChange={(e) => onChange(typedHost(e.target.value))}
        />
      ) : (
        <>
          <Input
            key="name"
            value={parts.name}
            placeholder="optional"
            aria-label={`Name${labelSuffix}`}
            {...field}
            onChange={(e) => typeName(e.target.value)}
          />
          <span aria-hidden className="text-muted-foreground">
            .
          </span>
        </>
      )}
      {active.length > 0 ? (
        <NativeSelect
          key="domain"
          aria-label={`Domain${labelSuffix}`}
          value={asText ? "" : parts.zone}
          {...problem(inDomain, inDomain, "w-auto max-w-[60%] flex-1 font-mono max-sm:h-10")}
          onChange={(e) => pickZone(e.target.value)}
        >
          {asText || parts.zone === "" ? <option value="">{asText ? "Another domain" : "Choose a domain"}</option> : null}
          {active.map((z) => (
            <option key={z.id} value={z.name}>
              {z.name}
            </option>
          ))}
        </NativeSelect>
      ) : null}
    </div>
  );
}
