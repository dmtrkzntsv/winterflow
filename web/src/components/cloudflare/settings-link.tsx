import type { ReactNode } from "react";
import { ExternalLink } from "lucide-react";
import { Link } from "react-router-dom";

import { settingsPath } from "@/lib/routes";
import { cn } from "@/lib/utils";

// CloudflareSettingsLink opens Settings → Cloudflare in a new tab, so an
// unsaved form stays as it is. inline is for one in the middle of a sentence:
// it wraps with the text.
export function CloudflareSettingsLink({ children = "Open Cloudflare settings", inline = false }: { children?: ReactNode; inline?: boolean }) {
  return (
    <Link
      to={settingsPath("cloudflare")}
      target="_blank"
      rel="noreferrer"
      className={cn("font-medium underline underline-offset-4", !inline && "inline-flex items-center gap-0.5 max-sm:min-h-10")}
    >
      {children}
      <ExternalLink className={cn("size-3", inline && "ml-0.5 inline")} aria-hidden />
      <span className="sr-only">(opens in a new tab)</span>
    </Link>
  );
}
