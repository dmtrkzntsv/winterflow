import {
  BellRing,
  Braces,
  Building2,
  Cloud,
  Container,
  Cpu,
  Globe,
  HardDrive,
  KeyRound,
  LifeBuoy,
  LockKeyhole,
  LogIn,
  Plug,
  Server,
  Users,
  type LucideIcon,
} from "lucide-react";

import { serverSettingsPath, settingsPath } from "@/lib/routes";

// keywords are the other words a search for the item may use (⌘K).
export type SettingsItem = { label: string; to: string; icon: LucideIcon; keywords?: string[] };
export type SettingsSection = { title: string; items: SettingsItem[] };

// settingsSections is the Settings sub-menu (spec §6): the active server's
// sections, the organization's, and the
// account's (Password, or Set a password for an account made through a
// sign-in provider, which has none yet; Sign-in methods only when a
// sign-in provider is configured, Connected apps only when MCP clients can
// connect). A server connected to the cloud has Recovery keys; on its own
// local UI (connected) the rest is the shared variables, as the cloud last
// sent them. A disconnected server has only its Overview, where it is
// removed: the rest is its agent's. The layout and the ⌘K palette both read it.
export function settingsSections({
  server,
  hasPassword,
  hasProviders = false,
  oauthServer = false,
  connected = false,
}: {
  server: { id: string; name: string; recoveryKeys?: boolean; disconnected?: boolean } | null;
  hasPassword: boolean;
  hasProviders?: boolean;
  oauthServer?: boolean;
  connected?: boolean;
}): SettingsSection[] {
  const sections: SettingsSection[] = [];
  if (server) {
    const overview: SettingsItem = {
      label: "Overview",
      to: serverSettingsPath(server.id, "general"),
      icon: Server,
      keywords: ["general", "version", "update"],
    };
    const ofAgent: SettingsItem[] = [
      {
        label: "Agent",
        to: serverSettingsPath(server.id, "agent"),
        icon: Cpu,
        keywords: ["commands", "backups", "retention", "monitoring", "metrics", "ports", "settings"],
      },
      { label: "Domains", to: serverSettingsPath(server.id, "domains"), icon: Globe, keywords: ["hostname", "tls", "https", "certificate", "ingress", "proxy"] },
      { label: "Storage", to: serverSettingsPath(server.id, "storages"), icon: HardDrive, keywords: ["storages", "s3", "bucket", "backup", "folder"] },
      { label: "Docker", to: serverSettingsPath(server.id, "docker"), icon: Container, keywords: ["volumes", "networks", "registries", "images"] },
    ];
    if (connected || server.recoveryKeys) {
      ofAgent.push({
        label: "Recovery keys",
        to: serverSettingsPath(server.id, "recovery-keys"),
        icon: LifeBuoy,
        keywords: ["local", "offline", "sign in", "fingerprint", "certificate"],
      });
    }
    sections.push({ title: `Server · ${server.name}`, items: server.disconnected ? [overview] : [overview, ...ofAgent] });
  }
  const variables: SettingsItem = {
    label: "Shared variables",
    to: settingsPath("variables"),
    icon: Braces,
    keywords: ["env", "environment", "secrets"],
  };
  if (connected) {
    sections.push({ title: "Winterflow cloud", items: [variables] });
    return sections;
  }
  sections.push({
    title: "Organization",
    items: [
      { label: "Profile", to: settingsPath("organization"), icon: Building2, keywords: ["general", "organization", "name"] },
      { label: "Members", to: settingsPath("members"), icon: Users },
      variables,
      { label: "Cloudflare", to: settingsPath("cloudflare"), icon: Cloud, keywords: ["tunnel", "dns", "domain", "publish"] },
      { label: "Notifications", to: settingsPath("notifications"), icon: BellRing, keywords: ["alerts", "rules", "channels", "email", "telegram"] },
    ],
  });
  const account: SettingsItem[] = [];
  account.push({ label: hasPassword ? "Password" : "Set a password", to: settingsPath("password"), icon: LockKeyhole });
  if (hasProviders) account.push({ label: "Sign-in methods", to: settingsPath("identities"), icon: LogIn });
  account.push({ label: "API tokens", to: settingsPath("tokens"), icon: KeyRound, keywords: ["pat", "token", "api", "mcp"] });
  if (oauthServer) account.push({ label: "Connected apps", to: settingsPath("connected-apps"), icon: Plug });
  sections.push({ title: "Account", items: account });
  return sections;
}
