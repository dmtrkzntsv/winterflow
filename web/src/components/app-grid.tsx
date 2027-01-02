import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { Boxes, FileCode2, LayoutTemplate, TriangleAlert } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { AppIcon } from "@/components/app-icon";
import { CatalogLogo } from "@/components/catalog-logo";
import { EmptyState } from "@/components/empty-state";
import { StatusPill } from "@/components/status";
import type { App } from "@/context/apps-context-base";
import { useApps } from "@/context/use-apps";
import { useServerPath } from "@/context/use-server-path";
import { useServers } from "@/context/use-servers";
import { useAddressRegistrations } from "@/hooks/use-registrations";
import { useTemplatesApi } from "@/hooks/use-templates-api";
import { appWarning, filterApps, FILTER_THRESHOLD, primaryAddress, type AppWarning, type Published } from "@/lib/app-summary";
import { usePublications } from "@/lib/cloudflare";
import type { RegisteredDomain } from "@/lib/domains";
import { TILE_GRID } from "@/lib/grid";
import { useInstance } from "@/lib/instance";
import { appLabel } from "@/lib/kpi";
import { appSub, newAppSub } from "@/lib/routes";
import { appStatus } from "@/lib/status";
import { cn } from "@/lib/utils";
import type { InstanceView, TemplateSummary } from "@/lib/templates";
import { TUNNEL } from "@/types/app-config";

function AppTileSkeleton() {
  return (
    <Card role="status" aria-label="Loading apps" className="flex items-center gap-3 p-3.5">
      <div className="frost size-10 shrink-0 rounded-lg" />
      <div className="flex-1 space-y-2">
        <div className="frost h-3.5 w-24 rounded" />
        <div className="frost h-3 w-32 rounded" />
      </div>
    </Card>
  );
}

// NoApps is the Apps page of a server without apps: one sentence and the
// two most common ways to start (both outline: the header's New app is the
// page's one filled button). A connected server has no templates.
function NoApps() {
  const toServer = useServerPath();
  const { connected } = useInstance();
  return (
    <EmptyState
      icon={Boxes}
      title="Run your first app"
      action={
        <div className="flex flex-wrap justify-center gap-2">
          {connected ? null : (
            <Button asChild variant="outline">
              <Link to={toServer(newAppSub("template"))}>
                <LayoutTemplate className="size-4" aria-hidden /> From a template
              </Link>
            </Button>
          )}
          <Button asChild variant="outline">
            <Link to={toServer(newAppSub("compose"))}>
              <FileCode2 className="size-4" aria-hidden /> Compose file
            </Link>
          </Button>
        </div>
      }
    />
  );
}

// AppCard is one app: icon, name (the link to the app, covering the card),
// its status, the address it opens at, and at most one warning. The address
// is its own external link above the card's.
function AppCard({
  app,
  code,
  failed = false,
  warning,
  registrations,
  publications,
  index,
  template,
  instance,
}: {
  app: App;
  code: number | undefined;
  failed?: boolean;
  warning: AppWarning | null;
  registrations: RegisteredDomain[];
  publications: Published;
  index: number;
  template?: TemplateSummary;
  instance?: InstanceView;
}) {
  const toServer = useServerPath();
  const address = primaryAddress(app, registrations, [], publications);
  const named = Boolean(app.name?.trim());
  const upgradeAvailable = template?.source === "catalog" && instance !== undefined && instance.revision < template.latest_revision;
  return (
    <li className="app-card-in relative min-w-0" style={{ animationDelay: `${Math.min(index, 5) * 20}ms` }}>
      <Card className="flex h-full items-center gap-3 p-3.5 transition-colors duration-150 hover:border-primary/40">
        {template?.source === "catalog" ? <CatalogLogo template={template} icon={app.icon} color={app.color} className="size-10 shrink-0 rounded-lg text-base" /> : <AppIcon name={app.name} icon={app.icon} color={app.color} className="size-10 shrink-0 rounded-lg text-base" />}
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex items-center justify-between gap-2">
            <Link
              to={toServer(appSub(app.id, warning?.tab))}
              className={cn(
                "truncate text-sm font-semibold tracking-tight after:absolute after:inset-0 after:rounded-xl focus-visible:outline-none focus-visible:after:ring-2 focus-visible:after:ring-ring",
                !named && "font-medium text-muted-foreground",
              )}
            >
              {appLabel(app.name)}
            </Link>
            <StatusPill status={appStatus(code, failed)} />
          </div>
          {address || warning || upgradeAvailable ? (
            <div className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
              {address?.pending ? (
                <span className="truncate">{address.host}</span>
              ) : address ? (
                <a
                  href={address.url}
                  target="_blank"
                  rel="noreferrer"
                  className="relative z-10 truncate transition-colors duration-150 hover:text-foreground hover:underline max-sm:-my-3 max-sm:py-3"
                >
                  {address.host}
                </a>
              ) : null}
              {upgradeAvailable ? <span className="relative z-10 ml-auto shrink-0 rounded-full bg-status-warn/15 px-2 py-0.5 text-[11px] font-medium">Upgrade available</span> : null}
              {warning ? (
                <span className="ml-auto inline-flex shrink-0 items-center gap-1 rounded-full bg-status-warn/15 px-2 py-0.5 text-[11px] font-medium text-foreground">
                  <TriangleAlert className="size-3 text-status-warn" aria-hidden />
                  {warning.label}
                </span>
              ) : null}
            </div>
          ) : null}
        </div>
      </Card>
    </li>
  );
}

// AppGrid is the active server's apps as cards (a filter box once there
// are more than FILTER_THRESHOLD), or the invitation to run the first one.
// needsLook says whether an app's tile belongs under "Needs attention": a
// failed deploy, or a status that is neither running, stopped nor unknown.
function needsLook(code: number | undefined, failed: boolean): boolean {
  const tone = appStatus(code, failed).tone;
  return tone === "bad" || tone === "warn";
}

export function AppGrid() {
  const { apps, statusByApp, backupsByApp, staleVarsByApp, deployFailures, loading, error } = useApps();
  const { activeServerId, servers } = useServers();
  const disconnected = Boolean(servers?.find((s) => s.id === activeServerId)?.disconnectedAt);
  const registrations = useAddressRegistrations(activeServerId);
  // One read for the server's cards, only if one has a Cloudflare address.
  const publishes = apps.some((a) => (a.domains ?? []).some((d) => d.via === TUNNEL));
  const publications = usePublications(publishes ? (activeServerId ?? "") : "");
  const templatesApi = useTemplatesApi();
  const { connected } = useInstance();
  const [catalog, setCatalog] = useState<{ serverId: string | null; templates: TemplateSummary[]; instances: InstanceView[] }>({ serverId: null, templates: [], instances: [] });
  useEffect(() => {
    let current = true;
    if (!activeServerId || connected) return;
    Promise.all([templatesApi.listTemplates(), templatesApi.listInstances({ serverId: activeServerId })]).then(([templates, instances]) => {
      if (current) setCatalog({ serverId: activeServerId, templates, instances });
    }, () => {});
    return () => { current = false; };
  }, [activeServerId, templatesApi, connected]);
  const currentCatalog = catalog.serverId === activeServerId ? catalog : { serverId: activeServerId, templates: [], instances: [] };
  const [query, setQuery] = useState("");
  // The page outlives a server switch: a query typed on one server is not
  // carried to the next.
  const [queryServer, setQueryServer] = useState(activeServerId);
  if (queryServer !== activeServerId) {
    setQueryServer(activeServerId);
    setQuery("");
  }

  if (loading && apps.length === 0) {
    return (
      <div className={TILE_GRID}>
        <AppTileSkeleton />
        <AppTileSkeleton />
        <AppTileSkeleton />
      </div>
    );
  }
  const problem = error ? <p className="text-sm text-destructive">{error}</p> : null;
  if (problem && apps.length === 0) return problem;
  if (apps.length === 0) {
    return disconnected ? <EmptyState icon={Boxes} title="No apps." /> : <NoApps />;
  }

  // Only an app list long enough to show the filter box is filtered by it.
  const filtering = apps.length > FILTER_THRESHOLD;
  const shown = filtering ? filterApps(apps, query) : apps;
  // Apps that need a look (a failed deploy, a problem or restarting
  // container, some containers down, or the card's warning chip: a failing
  // backup, shared variables to reload) come first under their own heading;
  // the rest follow as "All apps". With nothing to look at, one plain grid.
  const attention = shown.filter(
    (app) =>
      needsLook(statusByApp[app.id], Boolean(deployFailures?.[app.id])) ||
      appWarning(backupsByApp?.[app.id], staleVarsByApp?.[app.id], statusByApp[app.id]) !== null,
  );
  const groups =
    attention.length === 0
      ? // Same key as "All apps": a card keeps its place (and focus) when
        // the first app comes to need attention or the last one stops.
        [{ key: "rest", title: null as string | null, apps: shown }]
      : [
          { key: "attention", title: "Needs attention", apps: attention },
          ...(attention.length < shown.length
            ? [{ key: "rest", title: "All apps" as string | null, apps: shown.filter((app) => !attention.includes(app)) }]
            : []),
        ];
  return (
    <div className="space-y-3">
      {/* The list below is the last one read. */}
      {problem}
      {filtering ? (
        <Input
          type="search"
          aria-label="Filter apps"
          placeholder="Filter apps"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          className="max-w-xs"
        />
      ) : null}
      {shown.length === 0 ? (
        <p className="text-sm text-muted-foreground">No app matches “{query.trim()}”.</p>
      ) : (
        groups.map((group) => (
          <section key={group.key} className="space-y-2">
            {group.title ? (
              <h2 className="text-sm font-medium text-muted-foreground">{group.title}</h2>
            ) : null}
            <ul aria-label={group.title ?? "Apps"} className={TILE_GRID}>
              {group.apps.map((app, index) => (
                <AppCard
                  key={app.id}
                  app={app}
                  code={statusByApp[app.id]}
                  failed={Boolean(deployFailures?.[app.id])}
                  warning={appWarning(backupsByApp?.[app.id], staleVarsByApp?.[app.id], statusByApp[app.id])}
                  registrations={registrations}
                  publications={publications}
                  index={index}
                  template={currentCatalog.templates.find((t) => t.id === app.templateId)}
                  instance={disconnected ? undefined : currentCatalog.instances.find((i) => i.app_id === app.id && i.template_id === app.templateId)}
                />
              ))}
            </ul>
          </section>
        ))
      )}
    </div>
  );
}
