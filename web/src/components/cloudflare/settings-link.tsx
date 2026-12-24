import type { ReactNode } from "react";
import { ExternalLink } from "lucide-react";
import { Link } from "react-router-dom";

import { settingsPath } from "@/lib/routes";

// CloudflareSettingsLink opens Settings → Cloudflare in a new tab, so an
// unsaved form stays as it is.
export function CloudflareSettingsLink({ children = "Open Cloudflare settings" }: { children?: ReactNode }) {
  return (
    <Link
      to={settingsPath("cloudflare")}
      target="_blank"
      rel="noreferrer"
      className="inline-flex items-center gap-0.5 font-medium underline underline-offset-4 max-sm:min-h-10"
    >
      {children}
      <ExternalLink className="size-3" aria-hidden />
      <span className="sr-only">(opens in a new tab)</span>
    </Link>
  );
}
