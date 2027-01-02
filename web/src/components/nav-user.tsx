import { ChevronsUpDown, LogOut, MonitorX, UserCog } from "lucide-react";
import { useTranslation } from "react-i18next";

import { SidebarLink } from "@/components/sidebar-link";
import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { SidebarMenu, SidebarMenuButton, SidebarMenuItem } from "@/components/ui/sidebar";
import { useSidebar } from "@/components/ui/use-sidebar";
import { useAuth } from "@/context/use-auth";
import { useUser } from "@/context/use-user";
import { useThemePreference } from "@/hooks/use-theme";
import { useInstance } from "@/lib/instance";
import { initials } from "@/lib/members";
import { settingsPath } from "@/lib/routes";
import { THEME_OPTIONS } from "@/lib/theme-options";
import type { ThemePreference } from "@/lib/theme";

// NavUser is the account footer of the sidebar: who is signed in, Account
// settings (the account's pages in Settings: password, sign-in methods, API
// tokens, connected apps), the theme, Sign out, and Sign out everywhere
// (every browser's session; API tokens and connected apps keep working).
// A connected server has no accounts: it says how this browser signed in and
// keeps the theme and Sign out.
export function NavUser() {
  const { isMobile } = useSidebar();
  const { logout, logoutAll } = useAuth();
  const { user, loading } = useUser();
  const [theme, setTheme] = useThemePreference();
  const { t } = useTranslation();
  const { connected } = useInstance();
  const displayName = connected ? "Recovery key" : user?.name ?? (loading ? "Loading..." : "Unknown user");
  // The same initials as the member list (one helper for every avatar).
  const avatarFallback = user?.name?.trim() ? initials(user.name, "") : "WF";

  const identity = (
    <>
      <Avatar className="h-8 w-8 rounded-lg">
        <AvatarImage src={user?.picture} alt={displayName} />
        <AvatarFallback className="rounded-lg">{avatarFallback}</AvatarFallback>
      </Avatar>
      <div className="grid flex-1 text-left text-sm leading-tight">
        <span className="truncate font-medium">{displayName}</span>
      </div>
    </>
  );

  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <SidebarMenuButton
              size="lg"
              className="data-[state=open]:bg-sidebar-accent data-[state=open]:text-sidebar-accent-foreground"
            >
              {identity}
              <ChevronsUpDown className="ml-auto size-4" />
            </SidebarMenuButton>
          </DropdownMenuTrigger>
          <DropdownMenuContent
            className="w-(--radix-dropdown-menu-trigger-width) min-w-56 rounded-lg"
            side={isMobile ? "bottom" : "right"}
            align="end"
            sideOffset={4}
          >
            <DropdownMenuLabel className="p-0 font-normal">
              <div className="flex items-center gap-2 px-1 py-1.5 text-left text-sm">{identity}</div>
            </DropdownMenuLabel>
            <DropdownMenuSeparator />
            {connected ? null : (
              <>
                <DropdownMenuItem asChild className="min-h-10">
                  <SidebarLink to={settingsPath("password")}>
                    <UserCog />
                    Account settings
                  </SidebarLink>
                </DropdownMenuItem>
                <DropdownMenuSeparator />
              </>
            )}
            <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">Theme</DropdownMenuLabel>
            <DropdownMenuRadioGroup value={theme} onValueChange={(v) => setTheme(v as ThemePreference)}>
              {THEME_OPTIONS.map((item) => (
                <DropdownMenuRadioItem
                  key={item.value}
                  value={item.value}
                  aria-label={item.label}
                  className="min-h-10 gap-2"
                >
                  <item.icon className="size-4" aria-hidden />
                  {item.label}
                </DropdownMenuRadioItem>
              ))}
            </DropdownMenuRadioGroup>
            <DropdownMenuSeparator />
            <DropdownMenuItem className="min-h-10" onClick={() => void logout()}>
              <LogOut />
              {t("auth.logout")}
            </DropdownMenuItem>
            {connected ? null : (
              <DropdownMenuItem className="min-h-10" onClick={() => void logoutAll()}>
                <MonitorX />
                {t("auth.logoutAll")}
              </DropdownMenuItem>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      </SidebarMenuItem>
    </SidebarMenu>
  );
}
