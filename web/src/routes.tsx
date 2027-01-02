import type { RouteObject } from "react-router-dom";

import { CloudOnly, CloudOnlyScreen } from "@/components/cloud-managed";
import { WhileInCloud } from "@/components/disconnected";
import { LegacyRedirect } from "@/components/legacy-redirect";
import { RequireAuth } from "@/components/require-auth";
import { NotFound } from "@/components/not-found";
import { DefaultServer, ServerScope } from "@/components/server-routes";
import { SettingsIndex, SettingsLayout } from "@/layouts/settings-layout";
import {
  INBOX_PATH,
  NEW_TEMPLATE_PATH,
  RUNS_PATH,
  SETTINGS_PATH,
  TEMPLATES_PATH,
  legacyAlertsTarget,
  legacyServerSettingsTarget,
  legacyTemplateTarget,
  newAppPath,
  settingsPath,
} from "@/lib/routes";
import AppDetailsPage from "@/pages/app-details";
import HomePage from "@/pages/home";
import InboxPage from "@/pages/inbox";
import MonitoringPage from "@/pages/monitoring";
import NewAppPage from "@/pages/new-app";
import OrgMembersPage from "@/pages/org-members";
import OrgTemplatesPage from "@/pages/org-templates";
import RunsPage from "@/pages/runs";
import {
  ServerAgentPage,
  ServerDockerPage,
  ServerDomainsPage,
  ServerGeneralPage,
  ServerRecoveryKeysPage,
  ServerStoragesPage,
} from "@/pages/server-settings";
import SettingsCloudflarePage from "@/pages/settings-cloudflare";
import NotificationsSettingsPage from "@/pages/settings-notifications";
import OAuthAuthorizePage from "@/pages/oauth-authorize";
import SecretRequestPage from "@/pages/secret-request";
import SharedVariablesSettingsPage from "@/pages/settings-shared-variables";
import TemplatePage from "@/pages/template-page";
import UserConnectedAppsPage from "@/pages/user-connected-apps";
import UserIdentitiesPage from "@/pages/user-identities";
import UserPasswordPage from "@/pages/user-password";
import UserTokensPage from "@/pages/user-tokens";

// appRoutes is everything inside the signed-in shell (AppLayout): the
// route table of the UX rebuild (spec §2), then every pre-rebuild URL sent
// to its new place, so bookmarks, alert e-mails and open tabs keep working.
// CloudOnly marks the pages a server connected to the cloud doesn't have,
// WhileInCloud those a server disconnected from it no longer has.
export const appRoutes: RouteObject[] = [
  { path: "/", element: <DefaultServer fallback={<HomePage />} /> },
  {
    path: "/server/:serverId",
    element: <ServerScope />,
    children: [
      { index: true, element: <HomePage /> },
      {
        path: "new",
        element: (
          <CloudOnly title="New app from a template" when={(search) => search.get("from") === "template"}>
            <WhileInCloud title="New app">
              <NewAppPage />
            </WhileInCloud>
          </CloudOnly>
        ),
      },
      { path: "app/:appId", element: <AppDetailsPage /> },
      { path: "monitoring", element: <MonitoringPage /> },
      {
        path: "settings",
        element: <SettingsLayout />,
        children: [
          // The pre-rebuild tabbed page: ?tab= picks the section.
          {
            index: true,
            element: (
              <LegacyRedirect
                to={({ params, search }) => legacyServerSettingsTarget(params.serverId ?? "", search.get("tab"))}
              />
            ),
          },
          { path: "general", element: <ServerGeneralPage /> },
          { path: "agent", element: <WhileInCloud title="Agent"><ServerAgentPage /></WhileInCloud> },
          { path: "domains", element: <WhileInCloud title="Domains"><ServerDomainsPage /></WhileInCloud> },
          { path: "storages", element: <WhileInCloud title="Storage"><ServerStoragesPage /></WhileInCloud> },
          { path: "docker", element: <WhileInCloud title="Docker"><ServerDockerPage /></WhileInCloud> },
          { path: "recovery-keys", element: <WhileInCloud title="Recovery keys"><ServerRecoveryKeysPage /></WhileInCloud> },
        ],
      },
      // Before the rebuild: Add app and From template.
      { path: "create-app", element: <LegacyRedirect to={({ params }) => newAppPath(params.serverId ?? "", "compose")} /> },
      {
        path: "create-app/template",
        element: <LegacyRedirect to={({ params }) => newAppPath(params.serverId ?? "", "template")} />,
      },
    ],
  },
  { path: INBOX_PATH, element: <CloudOnly title="Inbox"><InboxPage /></CloudOnly> },
  { path: RUNS_PATH, element: <RunsPage /> },
  { path: TEMPLATES_PATH, element: <CloudOnly title="Templates"><OrgTemplatesPage /></CloudOnly> },
  { path: NEW_TEMPLATE_PATH, element: <CloudOnly title="Templates"><TemplatePage /></CloudOnly> },
  { path: `${TEMPLATES_PATH}/:templateId`, element: <CloudOnly title="Templates"><TemplatePage /></CloudOnly> },
  {
    path: SETTINGS_PATH,
    element: <SettingsLayout />,
    children: [
      { index: true, element: <SettingsIndex /> },
      { path: "organization", element: <CloudOnly title="Organization"><OrgMembersPage section="organization" /></CloudOnly> },
      { path: "members", element: <CloudOnly title="Members"><OrgMembersPage section="members" /></CloudOnly> },
      { path: "variables", element: <SharedVariablesSettingsPage /> },
      { path: "cloudflare", element: <CloudOnly title="Cloudflare"><SettingsCloudflarePage /></CloudOnly> },
      { path: "notifications", element: <CloudOnly title="Notifications"><NotificationsSettingsPage /></CloudOnly> },
      { path: "password", element: <CloudOnly title="Password"><UserPasswordPage /></CloudOnly> },
      { path: "tokens", element: <CloudOnly title="API tokens"><UserTokensPage /></CloudOnly> },
      { path: "identities", element: <CloudOnly title="Sign-in methods"><UserIdentitiesPage /></CloudOnly> },
      { path: "connected-apps", element: <CloudOnly title="Connected apps"><UserConnectedAppsPage /></CloudOnly> },
    ],
  },
  // Before the rebuild: the organization's and the user's pages.
  { path: "/org/members", element: <LegacyRedirect to={settingsPath("members")} /> },
  { path: "/org/variables", element: <LegacyRedirect to={settingsPath("variables")} /> },
  {
    path: "/org/alerts",
    element: <LegacyRedirect to={({ search }) => legacyAlertsTarget(search.get("tab"))} />,
  },
  { path: "/org/templates", element: <LegacyRedirect to={TEMPLATES_PATH} /> },
  { path: "/org/templates/new", element: <LegacyRedirect to={NEW_TEMPLATE_PATH} /> },
  {
    path: "/org/templates/:templateId",
    element: (
      <LegacyRedirect to={({ params, search }) => legacyTemplateTarget(params.templateId ?? "", search.get("tab"))} />
    ),
  },
  { path: "/user/password", element: <LegacyRedirect to={settingsPath("password")} /> },
  { path: "/user/tokens", element: <LegacyRedirect to={settingsPath("tokens")} /> },
  { path: "/user/identities", element: <LegacyRedirect to={settingsPath("identities")} /> },
  { path: "/user/connected-apps", element: <LegacyRedirect to={settingsPath("connected-apps")} /> },
  { path: "*", element: <NotFound /> },
];

// fullPageRoutes are the signed-in pages outside the shell, each behind
// RequireAuth (a signed-out visit goes to /login?next= and comes back): an
// MCP client's consent screen and a secret link an agent handed the user.
export const fullPageRoutes: RouteObject[] = [
  {
    path: "/oauth/authorize",
    element: (
      <RequireAuth>
        <CloudOnlyScreen>
          <OAuthAuthorizePage />
        </CloudOnlyScreen>
      </RequireAuth>
    ),
  },
  {
    path: "/secrets/:token",
    element: (
      <RequireAuth>
        <CloudOnlyScreen>
          <SecretRequestPage />
        </CloudOnlyScreen>
      </RequireAuth>
    ),
  },
];
