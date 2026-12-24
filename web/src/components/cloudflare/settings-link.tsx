import type { ReactNode } from "react";
import { ExternalLink } from "lucide-react";
import { Link } from "react-router-dom";

import { settingsPath } from "@/lib/routes";
import { cn } from "@/lib/utils";

// CloudflareSettingsLink opens Settings → Cloudflare in a new tab, so an
// unsaved form stays as it is. inline is for one in the middle of a sentence:
// it wraps with the text, its last word and the icon together.
export function CloudflareSettingsLink({ children = "Open Cloudflare settings", inline = false }: { children?: ReactNode; inline?: boolean }) {
  const icon = <ExternalLink className={cn("size-3", inline && "ml-0.5 inline")} aria-hidden />;
  const lastWord = inline && typeof children === "string" ? children.lastIndexOf(" ") + 1 : -1;
  return (
    <Link
      to={settingsPath("cloudflare")}
      target="_blank"
      rel="noreferrer"
      className={cn("font-medium underline underline-offset-4", !inline && "inline-flex items-center gap-0.5 max-sm:min-h-10")}
    >
      {lastWord >= 0 ? (
        <>
          {(children as string).slice(0, lastWord)}
          <span className="whitespace-nowrap">
            {(children as string).slice(lastWord)}
            {icon}
          </span>
        </>
      ) : (
        <>
          {children}
          {icon}
        </>
      )}
      <span className="sr-only">(opens in a new tab)</span>
    </Link>
  );
}
