import { Link, Navigate, NavLink, Outlet, useLocation } from "react-router-dom";
import { ChevronLeft, ChevronRight } from "lucide-react";

import { PageHeader } from "@/components/page-header";
import { useProfile } from "@/context/use-profile";
import { useServers } from "@/context/use-servers";
import { useIsMobile } from "@/hooks/use-mobile";
import { useSettingsSections } from "@/hooks/use-settings-sections";
import { useInstance } from "@/lib/instance";
import { SETTINGS_PATH, serverSettingsPath, settingsPath } from "@/lib/routes";
import type { SettingsSection } from "@/lib/settings-nav";
import { cn } from "@/lib/utils";

function SettingsMenu({ sections, large = false }: { sections: SettingsSection[]; large?: boolean }) {
  return (
    <nav aria-label="Settings" className="space-y-6">
      {sections.map((section) => (
        <div key={section.title} className="space-y-1">
          <h2 className="truncate px-2 text-xs font-medium text-muted-foreground">{section.title}</h2>
          <ul className="space-y-0.5">
            {section.items.map((item) => (
              <li key={item.to}>
                <NavLink
                  to={item.to}
                  className={({ isActive }) =>
                    cn(
                      "flex items-center gap-2 rounded-md px-2 text-sm transition-colors duration-150 hover:bg-accent hover:text-accent-foreground",
                      large ? "min-h-11" : "min-h-8",
                      isActive && "bg-accent font-medium text-accent-foreground",
                    )
                  }
                >
                  <item.icon className="size-4 shrink-0 text-muted-foreground" aria-hidden />
                  <span className="flex-1 truncate">{item.label}</span>
                  {large ? <ChevronRight className="size-4 text-muted-foreground" aria-hidden /> : null}
                </NavLink>
              </li>
            ))}
          </ul>
        </div>
      ))}
    </nav>
  );
}

// SettingsLayout is the one Settings area (spec §6): the sub-menu in a left
// column beside the page on a desktop; on a phone /settings is the menu as
// a list and every sub-page shows alone with a way back to it. The page
// keeps one place in the tree whatever the width, so crossing the phone
// breakpoint (a tablet turned) never remounts it: typed values and an open
// dialog stay.
export function SettingsLayout() {
  const sections = useSettingsSections();
  const isMobile = useIsMobile();
  const { profile } = useProfile();
  const { pathname } = useLocation();
  const atIndex = pathname.replace(/\/+$/, "") === SETTINGS_PATH;

  // A user on a temporary password may only set a new one: every other
  // Settings page bounces back to Password, so the menu and the way back to
  // it are left out.
  const plain = !!profile?.must_change_password;
  const beside = !plain && !isMobile; // the menu in a column beside the page
  const menuOnly = !plain && isMobile && atIndex; // the phone's /settings
  const backLink = !plain && isMobile && !atIndex;

  return (
    <div className={cn(beside && "flex gap-8")}>
      {beside ? (
        <aside className="w-52 shrink-0">
          <SettingsMenu sections={sections} />
        </aside>
      ) : null}
      {menuOnly ? (
        <div className="space-y-6">
          <PageHeader title="Settings" />
          <SettingsMenu sections={sections} large />
        </div>
      ) : null}
      <div className={cn(beside && "min-w-0 flex-1", backLink && "space-y-4")}>
        {backLink ? (
          <Link
            to={SETTINGS_PATH}
            className="inline-flex min-h-10 items-center gap-1 text-sm text-muted-foreground transition-colors duration-150 hover:text-foreground"
          >
            <ChevronLeft className="size-4" aria-hidden />
            Settings
          </Link>
        ) : null}
        {menuOnly ? null : <Outlet />}
      </div>
    </div>
  );
}

// SettingsIndex is /settings on a desktop: the active server's General
// page, or the organization's when there is no server yet (on a connected
// server the shared variables, which it has of the organization's pages).
export function SettingsIndex() {
  const { activeServerId, servers, loading, loaded = true } = useServers();
  const { connected } = useInstance();
  // On a hard load the list isn't read yet (loading reads false while the
  // sign-in is checked): no server yet would be a guess.
  if ((loading || !loaded) && servers.length === 0) return null;
  return (
    <Navigate replace to={activeServerId ? serverSettingsPath(activeServerId) : settingsPath(connected ? "variables" : "organization")} />
  );
}
