"use client";

import { useState } from "react";
import { Check, ChevronsUpDown, Cloud, ExternalLink, Plus } from "lucide-react";

import { LogoSpinner } from "@/components/app-logo";
import { StatusDot } from "@/components/status";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { SidebarMenu, SidebarMenuButton, SidebarMenuItem } from "@/components/ui/sidebar";
import { useSidebar } from "@/components/ui/use-sidebar";
import type { Server } from "@/context/servers-context-base";
import { useServers } from "@/context/use-servers";
import { useInstance } from "@/lib/instance";
import { shortcutLabel } from "@/lib/keyboard";
import { serverStatus } from "@/lib/status";

// WINTERFLOW_CLOUD_URL is where the standalone switcher's Cloud entry leads.
export const WINTERFLOW_CLOUD_URL = "https://winterflow.io/";

const LOGO_BOX =
  "bg-white text-sidebar-primary-soft flex aspect-square size-8 items-center justify-center rounded-lg border border-sidebar-border/50";

function Logo({ spinSignal }: { spinSignal?: number }) {
  return (
    <LogoSpinner size="md" containerClassName={LOGO_BOX} iconClassName="text-sidebar-primary-soft" spinSignal={spinSignal} />
  );
}

// useLogoSpin spins the logo while the pointer enters anywhere on the
// switcher, the same spin as hovering the logo itself.
function useLogoSpin() {
  const [spin, setSpin] = useState(0);
  return { spin, onMouseEnter: () => setSpin((n) => n + 1) };
}

// placeholderRow keeps the header stable (icon + two lines) while servers
// load or before the first one exists. On a connected server it is the
// whole header (fixed): nothing to press.
function placeholderRow(title: string, subtitle: string, fixed = false) {
  const row = (
    <>
      <Logo />
      <div className="grid flex-1 text-left text-sm leading-tight">
        <span className="truncate font-medium">{title}</span>
        <span className="truncate text-xs text-muted-foreground">{subtitle}</span>
      </div>
    </>
  );
  return (
    <SidebarMenu>
      <SidebarMenuItem>
        {fixed ? (
          <SidebarMenuButton size="lg" asChild className="hover:bg-transparent active:bg-transparent">
            <div>{row}</div>
          </SidebarMenuButton>
        ) : (
          <SidebarMenuButton size="lg">{row}</SidebarMenuButton>
        )}
      </SidebarMenuItem>
    </SidebarMenu>
  );
}

// ServerSwitcher heads the sidebar (spec §2). Distributed: the active
// server with its status, a menu of every server (status dot, ⌘1…⌘9) and
// Add server. Standalone: the one embedded server, in a menu that offers
// Winterflow Cloud for running several servers from one place. A server
// already connected to it is only named.
export function ServerSwitcher({ onAddServer }: { onAddServer?: () => void }) {
  const { isMobile, setOpenMobile } = useSidebar();
  const { servers, activeServer, selectServer, statusByServer, loading } = useServers();
  const logoSpin = useLogoSpin();
  const { connected, oneServer } = useInstance();

  if (!activeServer) {
    // Never collapse to nothing while loading or before the first server.
    if (loading) return placeholderRow("Winterflow", "Loading…");
    if (oneServer) return placeholderRow("Winterflow", "This server");
    return (
      <SidebarMenu>
        <SidebarMenuItem>
          <SidebarMenuButton size="lg" onClick={() => onAddServer?.()} className="cursor-pointer">
            <div className="flex aspect-square size-8 items-center justify-center rounded-lg border border-sidebar-border bg-sidebar-accent">
              <Plus className="size-4" />
            </div>
            <div className="grid flex-1 text-left text-sm leading-tight">
              <span className="truncate font-medium">Add a server</span>
              <span className="truncate text-xs text-muted-foreground">No servers yet</span>
            </div>
          </SidebarMenuButton>
        </SidebarMenuItem>
      </SidebarMenu>
    );
  }

  if (connected) return placeholderRow(activeServer.name, "This server", true);

  // Standalone: one embedded server, nothing to switch to here; the menu
  // names it and points at Winterflow Cloud.
  if (oneServer) {
    return (
      <SidebarMenu>
        <SidebarMenuItem>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <SidebarMenuButton
                size="lg"
                onMouseEnter={logoSpin.onMouseEnter}
                className="data-[state=open]:bg-sidebar-accent data-[state=open]:text-sidebar-accent-foreground"
              >
                <Logo spinSignal={logoSpin.spin} />
                <div className="grid flex-1 text-left text-sm leading-tight">
                  <span className="truncate font-medium">{activeServer.name}</span>
                  <span className="truncate text-xs text-muted-foreground">This server</span>
                </div>
                <ChevronsUpDown className="ml-auto" />
              </SidebarMenuButton>
            </DropdownMenuTrigger>
            <DropdownMenuContent
              className="w-(--radix-dropdown-menu-trigger-width) min-w-64 rounded-lg"
              align="start"
              side={isMobile ? "bottom" : "right"}
              sideOffset={4}
            >
              <DropdownMenuLabel className="text-xs text-muted-foreground">Server</DropdownMenuLabel>
              <div className="flex min-h-10 items-center gap-2 px-2 py-1.5 text-sm">
                <span className="truncate">{activeServer.name}</span>
                <Check role="img" className="ml-auto size-4" aria-label="Current server" />
              </div>
              <DropdownMenuSeparator />
              <DropdownMenuItem asChild className="min-h-12 cursor-pointer items-start gap-2.5 p-2">
                <a href={WINTERFLOW_CLOUD_URL} target="_blank" rel="noopener noreferrer">
                  <div className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-md border border-sidebar-border bg-sidebar-accent text-sidebar-primary-soft">
                    <Cloud className="size-4" aria-hidden />
                  </div>
                  <div className="grid min-w-0 flex-1 leading-tight">
                    <span className="font-medium">Winterflow Cloud</span>
                    <span className="text-xs text-muted-foreground">
                      Manage several servers from one place, from anywhere.
                    </span>
                  </div>
                  <ExternalLink className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                </a>
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </SidebarMenuItem>
      </SidebarMenu>
    );
  }

  const statusOf = (s: Server) =>
    serverStatus({ liveness: statusByServer?.[s.id], lastSeenAt: s.lastSeenAt, disconnectedAt: s.disconnectedAt, standalone: false });
  const current = statusOf(activeServer);
  const pick = (id: string) => {
    selectServer(id);
    if (isMobile) setOpenMobile(false);
  };

  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <SidebarMenuButton
              size="lg"
              onMouseEnter={logoSpin.onMouseEnter}
              className="data-[state=open]:bg-sidebar-accent data-[state=open]:text-sidebar-accent-foreground"
            >
              <Logo spinSignal={logoSpin.spin} />
              <div className="grid flex-1 text-left text-sm leading-tight">
                <span className="truncate font-medium">{activeServer.name}</span>
                <span className="flex items-center gap-1.5 truncate text-xs text-muted-foreground">
                  <StatusDot tone={current.tone} pulse={current.pulse} />
                  {current.label}
                </span>
              </div>
              <ChevronsUpDown className="ml-auto" />
            </SidebarMenuButton>
          </DropdownMenuTrigger>
          <DropdownMenuContent
            className="w-(--radix-dropdown-menu-trigger-width) min-w-56 rounded-lg"
            align="start"
            side={isMobile ? "bottom" : "right"}
            sideOffset={4}
          >
            <DropdownMenuLabel className="text-xs text-muted-foreground">Servers</DropdownMenuLabel>
            {servers.map((s, index) => {
              const status = statusOf(s);
              return (
                <DropdownMenuItem key={s.id} onClick={() => pick(s.id)} className="min-h-10 gap-2 p-2">
                  <StatusDot tone={status.tone} pulse={status.pulse} label={status.label} />
                  <span className="truncate">{s.name}</span>
                  {s.id === activeServer.id ? <Check role="img" className="size-4" aria-label="Current server" /> : null}
                  {index < 9 ? <DropdownMenuShortcut>{shortcutLabel(index + 1)}</DropdownMenuShortcut> : null}
                </DropdownMenuItem>
              );
            })}
            <DropdownMenuSeparator />
            <DropdownMenuItem className="min-h-10 gap-2 p-2" onClick={() => onAddServer?.()}>
              <div className="flex size-6 items-center justify-center rounded-md border bg-transparent">
                <Plus className="size-4" />
              </div>
              <div className="font-medium text-muted-foreground">Add server</div>
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </SidebarMenuItem>
    </SidebarMenu>
  );
}
