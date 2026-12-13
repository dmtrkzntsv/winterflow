import { useLocation } from "react-router-dom";
import { LayoutGrid, Plus } from "lucide-react";

import { useNewAppOpener } from "@/components/new-app/new-app-opener";
import { SidebarLink } from "@/components/sidebar-link";
import { StatusDot } from "@/components/status";
import { SidebarMenuSub, SidebarMenuSubButton, SidebarMenuSubItem } from "@/components/ui/sidebar";
import { useSidebar } from "@/components/ui/use-sidebar";
import { useApps } from "@/context/use-apps";
import { useServers } from "@/context/use-servers";
import { appLabel } from "@/lib/kpi";
import { appPath, appsPath } from "@/lib/routes";
import { isNavActive } from "@/lib/nav";
import { appStatus } from "@/lib/status";
import { cn } from "@/lib/utils";

// SIDEBAR_APPS is how many apps the sidebar lists before "All apps (N)":
// a big server shouldn't push the organization's pages out of sight.
export const SIDEBAR_APPS = 8;

// NavApps is the live app list under Apps: the active server's first
// SIDEBAR_APPS apps (and the open one, wherever it sits) with their status
// dots, "All apps (N)" when there are more, then New app, which opens the shell's chooser (the
// same as the Apps page's button; it lives above the sidebar, so closing
// the phone sheet first leaves it open). Hidden when the sidebar is
// collapsed to icons.
export function NavApps() {
  const { apps, statusByApp, deployFailures, loading } = useApps();
  const { activeServerId } = useServers();
  const { pathname } = useLocation();
  const { isMobile, setOpenMobile } = useSidebar();
  const openNewApp = useNewAppOpener();
  if (!activeServerId) return null;
  const serverApps = apps.filter((app) => app.serverId === activeServerId);
  const shown = serverApps.filter(
    (app, i) => i < SIDEBAR_APPS || isNavActive(pathname, appPath(activeServerId, app.id), true),
  );
  const hidden = serverApps.length - shown.length;

  return (
    <SidebarMenuSub>
      {loading && serverApps.length === 0 ? (
        <SidebarMenuSubItem>
          <span className="px-2 text-xs text-muted-foreground">Loading…</span>
        </SidebarMenuSubItem>
      ) : null}
      {shown.map((app) => {
        const to = appPath(activeServerId, app.id);
        const status = appStatus(statusByApp[app.id], Boolean(deployFailures?.[app.id]));
        return (
          <SidebarMenuSubItem key={app.id}>
            <SidebarMenuSubButton asChild isActive={pathname === to} className="max-lg:h-10">
              <SidebarLink to={to}>
                <StatusDot tone={status.tone} pulse={status.pulse} />
                <span className={cn("truncate", !app.name?.trim() && "text-muted-foreground")}>
                  {appLabel(app.name)}
                  <span className="sr-only">, {status.label}</span>
                </span>
              </SidebarLink>
            </SidebarMenuSubButton>
          </SidebarMenuSubItem>
        );
      })}
      {hidden > 0 ? (
        <SidebarMenuSubItem>
          <SidebarMenuSubButton asChild className="text-muted-foreground max-lg:h-10">
            <SidebarLink to={appsPath(activeServerId)}>
              <LayoutGrid />
              <span>All apps ({serverApps.length})</span>
            </SidebarLink>
          </SidebarMenuSubButton>
        </SidebarMenuSubItem>
      ) : null}
      {openNewApp ? (
        <SidebarMenuSubItem>
          <SidebarMenuSubButton asChild className="text-muted-foreground max-lg:h-10">
            <button
              type="button"
              className="w-full"
              onClick={() => {
                if (isMobile) setOpenMobile(false);
                openNewApp();
              }}
            >
              <Plus />
              <span>New app</span>
            </button>
          </SidebarMenuSubButton>
        </SidebarMenuSubItem>
      ) : null}
    </SidebarMenuSub>
  );
}
