import { AppIcon } from "@/components/app-icon";
import { AppMetricsTab } from "@/components/app-metrics";
import { AppCommandsTab } from "@/components/app-page/app-commands-tab";
import { DisconnectedNotice } from "@/components/disconnected";
import { NotFound } from "@/components/not-found";
import { TabsContent } from "@/components/ui/tabs";
import { UnderlineTabs } from "@/components/underline-tabs";
import { useApps } from "@/context/use-apps";
import { usePageTitle } from "@/layouts/use-page-title";
import { useTabParam } from "@/hooks/use-tab-param";
import { appLabel } from "@/lib/kpi";

const TABS = ["metrics", "commands"] as const;
type Tab = (typeof TABS)[number];

// DisconnectedApp is the page of an app on a disconnected server: what
// Winterflow holds of it itself, its charts and its command runs. The
// other tabs, the status and every action are the agent's, which answers
// no more.
export function DisconnectedApp({ appId, disconnectedAt }: { appId: string; disconnectedAt: string }) {
  const { apps, loading } = useApps();
  const [tab, setTab] = useTabParam<Tab>(TABS, "metrics");
  const app = apps.find((a) => a.id === appId);
  const name = app ? appLabel(app.name) : "";
  usePageTitle(name);
  if (!app) {
    if (loading) return null;
    return <NotFound title="App not found" description="This app doesn't exist on this server." />;
  }
  return (
    <div className="space-y-6">
      <header className="flex min-w-0 items-center gap-4">
        <AppIcon name={app.name} icon={app.icon} color={app.color} className="size-14 shrink-0 rounded-xl text-xl" />
        <h1 className="truncate text-2xl font-semibold tracking-tight">{name}</h1>
      </header>
      <DisconnectedNotice at={disconnectedAt} />
      <UnderlineTabs<Tab>
        value={tab}
        onValueChange={setTab}
        label="App sections"
        items={[
          { value: "metrics", label: "Metrics" },
          { value: "commands", label: "Commands" },
        ]}
      >
        <TabsContent value="metrics" className="mt-6">
          <AppMetricsTab key={app.id} serverId={app.serverId} appId={app.id} appName={name} alerts={false} />
        </TabsContent>
        <TabsContent value="commands" className="mt-6">
          <AppCommandsTab key={app.id} appId={app.id} serverId={app.serverId} commands={null} commandsLoading={false} running={false} />
        </TabsContent>
      </UnderlineTabs>
    </div>
  );
}
