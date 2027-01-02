import { useState, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { ExternalLink } from "lucide-react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { DisconnectedNotice } from "@/components/disconnected";
import { Disclosure } from "@/components/disclosure";
import { ErrorText } from "@/components/error-text";
import { PageHeader } from "@/components/page-header";
import { BackupsSettings } from "@/components/server-settings/backups-settings";
import { CommandsSettings } from "@/components/server-settings/commands-settings";
import { IngressSettingsSection } from "@/components/server-settings/ingress-settings";
import { MonitoringSettingsSection } from "@/components/server-settings/monitoring-settings";
import { PortsSettings } from "@/components/server-settings/ports-settings";
import { ProblemList } from "@/components/server-settings/problem-list";
import { RecoveryKeyReminder, RecoveryKeysSettings } from "@/components/server-settings/recovery-keys";
import type { SectionProps } from "@/components/server-settings/section-state";
import { Section } from "@/components/section";
import { StatusPill } from "@/components/status";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { apiBase } from "@/config";
import { useDocker, type Docker } from "@/context/use-docker";
import type { Server } from "@/context/servers-context-base";
import { useServers } from "@/context/use-servers";
import { useServerSettings } from "@/hooks/use-server-settings";
import { createJsonClient, jsonPost } from "@/lib/api";
import { buildReenrollCommand } from "@/lib/install-command";
import { useInstance } from "@/lib/instance";
import { serverFacts, versionLabel } from "@/lib/server-facts";
import { serverStatus } from "@/lib/status";
import { DockerSettings } from "@/pages/settings-docker";
import { DomainsSettings } from "@/pages/settings-domains";
import { StoragesSettings } from "@/pages/settings-storages";

// Settings → Server: one page per section (the sub-menu is SettingsLayout's).
// Each addresses the server in the URL through useDocker / useServers; the
// page bodies render their own PageHeader.

function NoServer() {
  return <p className="text-sm text-muted-foreground">Select a server to manage its settings.</p>;
}

// Fact is one line of the server's facts: the label left (with an optional
// hint under it), the value right; stacked on a phone.
function Fact({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
      <dt className="text-sm text-muted-foreground">
        {label}
        {hint ? <span className="block text-xs text-muted-foreground/80">{hint}</span> : null}
      </dt>
      <dd className="text-sm font-medium sm:text-right">{children}</dd>
    </div>
  );
}

// RELEASES_URL lists Winterflow's releases (semver tags, v0.1.0).
const RELEASES_URL = "https://github.com/dmtrkzntsv/winterflow/releases";

// AgentUpdate shows the agent's running version with the releases, and
// under Advanced asks the agent to update itself to a typed version (the
// API has no latest-version lookup yet). A connected server's agent is
// updated from the cloud.
function AgentUpdate({ docker, running }: { docker: Docker; running: string }) {
  const { connected } = useInstance();
  const [version, setVersion] = useState("");
  const [busy, setBusy] = useState(false);
  const target = version.trim();

  const update = async () => {
    setBusy(true);
    try {
      await docker.updateAgent(target);
      toast.success("Update started", { description: "The agent restarts on the new version in a moment." });
      setVersion("");
    } catch (e) {
      toast.error("Couldn't update the agent", { description: e instanceof Error ? e.message : undefined });
    } finally {
      setBusy(false);
    }
  };

  return (
    <Section title="Updates">
      <p className="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm">
        <span>{running ? `Running ${versionLabel(running)}` : "The agent hasn't reported its version yet."}</span>
        <a
          href={RELEASES_URL}
          target="_blank"
          rel="noreferrer"
          className="inline-flex items-center gap-1 font-medium text-muted-foreground transition-colors duration-150 hover:text-foreground"
        >
          See releases
          <ExternalLink className="size-3.5" aria-hidden />
        </a>
      </p>
      {connected ? (
        <p className="text-sm text-muted-foreground">Update the agent in Winterflow cloud.</p>
      ) : (
        <Disclosure label="Advanced">
          <p className="text-sm text-muted-foreground">Installs a specific release from GitHub.</p>
          <form
            className="flex flex-col gap-2 sm:flex-row sm:items-end"
            onSubmit={(e) => {
              e.preventDefault();
              if (target && !busy) void update();
            }}
          >
            <div className="grid flex-1 gap-1.5 sm:max-w-xs">
              <Label htmlFor="agent-version">Version</Label>
              <Input
                id="agent-version"
                placeholder="e.g. v0.1.0"
                autoComplete="off"
                spellCheck={false}
                value={version}
                onChange={(e) => setVersion(e.target.value)}
              />
            </div>
            <Button type="submit" variant="outline" disabled={busy || !target}>
              {busy ? "Updating…" : "Update"}
            </Button>
          </form>
          <p className="text-xs text-muted-foreground">
            The agent downloads that release, replaces itself and restarts. Only a newer version is applied.
          </p>
        </Disclosure>
      )}
    </Section>
  );
}

// RemoveServer takes the server out of Winterflow (distributed only: the
// standalone build's one server is the process itself).
// A disconnected server has left already: what goes is its history.
function RemoveServer({ id, name, disconnected }: { id: string; name: string; disconnected: boolean }) {
  const [open, setOpen] = useState(false);
  const { refresh } = useServers();
  const navigate = useNavigate();

  const remove = async () => {
    try {
      await createJsonClient(apiBase).call("/api/v1/server/delete-server", jsonPost({ server_id: id }));
    } catch (e) {
      toast.error("Couldn't remove the server", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
    toast.success(`Removed ${name}`);
    await refresh();
    navigate("/", { replace: true });
  };

  return (
    <Section title="Remove server">
      <p className="text-sm text-muted-foreground">
        {disconnected
          ? "Takes this server and its history out of Winterflow. Nothing changes on the machine."
          : "Disconnects this server from Winterflow. Its apps keep running on the machine."}
      </p>
      <div>
        <Button variant="outline" onClick={() => setOpen(true)}>
          Remove server
        </Button>
      </div>
      <ConfirmDialog
        open={open}
        onOpenChange={setOpen}
        title={`Remove ${name}?`}
        description={
          disconnected ? (
            "Its apps, charts and the rest of its history disappear from Winterflow. Nothing changes on the machine."
          ) : (
            <>
              The server disconnects at once. Its apps disappear from Winterflow but keep running on the machine. To
              connect it again, run the installer on it with --reenroll:
              <code data-testid="reenroll-command" className="mt-2 block select-all break-all font-mono text-xs">
                {buildReenrollCommand(apiBase)}
              </code>
            </>
          )
        }
        confirmLabel="Remove server"
        pendingLabel="Removing…"
        onConfirm={remove}
      />
    </Section>
  );
}

// ServerGeneralPage is the server's General page: its name, whether its
// agent is connected, what the agent reported about the machine (read-only:
// the API has no rename) and the agent update. A disconnected server has the
// facts as last reported, and can only be removed.
export function ServerGeneralPage() {
  const docker = useDocker();
  const { activeServer, statusByServer } = useServers();
  const { oneServer } = useInstance();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  const caps = activeServer.capabilities ?? {};
  const status = serverStatus({
    liveness: statusByServer[activeServer.id],
    lastSeenAt: activeServer.lastSeenAt,
    disconnectedAt: activeServer.disconnectedAt,
    standalone: oneServer,
  });
  const left = activeServer.disconnectedAt;
  return (
    <div className="space-y-8">
      <PageHeader title="Overview" subtitle="This server and the agent that runs it." />
      {left ? (
        <DisconnectedNotice at={left} />
      ) : (
        <RecoveryKeyReminder
          key={`keys-${activeServer.id}`}
          server={activeServer}
          online={oneServer || statusByServer[activeServer.id] === "online"}
        />
      )}
      <Section title="Server">
        <dl className="divide-y divide-border/70 rounded-xl border bg-card">
          <Fact label="Name">{activeServer.name}</Fact>
          <Fact label="Status">
            <StatusPill status={status} />
          </Fact>
          {serverFacts(caps).map((f) => (
            <Fact key={f.label} label={f.label} hint={f.hint}>
              {f.value}
            </Fact>
          ))}
        </dl>
      </Section>
      {left ? null : <AgentUpdate key={activeServer.id} docker={docker} running={caps.version ?? ""} />}
      {oneServer ? null : (
        <RemoveServer key={`remove-${activeServer.id}`} id={activeServer.id} name={activeServer.name} disconnected={Boolean(left)} />
      )}
    </div>
  );
}

// useSectionProps reads a server's settings once for its page's sections.
function useSectionProps(server: Server, online: boolean): SectionProps {
  const state = useServerSettings(server.id);
  return { serverId: server.id, state, online, supported: !!server.features?.settings_server };
}

// AgentSettings is the Agent page of one server: the problems with the
// settings file and env lines on top, then Commands (an agent that runs
// them), Backups, Monitoring and App ports, each saved on its own. A read
// that failed before any answer is said once, for the whole page.
function AgentSettings({ server, online }: { server: Server; online: boolean }) {
  const props = useSectionProps(server, online);
  const answer = props.state.answer;
  const header = <PageHeader title="Agent" subtitle="Settings the server's agent keeps. Each section is saved on its own." />;
  if (!answer && props.state.error) {
    return (
      <div className="space-y-8">
        {header}
        <div className="space-y-3">
          <ErrorText text={props.state.error} prefix="Couldn't read the settings: " />
          <Button variant="outline" size="sm" onClick={() => void props.state.reload()}>
            Try again
          </Button>
        </div>
      </div>
    );
  }
  return (
    <div className="space-y-8">
      {header}
      {answer ? <ProblemList problems={answer.problems} section="file" /> : null}
      {server.features?.exec ? (
        <CommandsSettings serverId={server.id} state={props.state} online={online} canSave={!!server.features?.settings} />
      ) : null}
      <BackupsSettings {...props} />
      <MonitoringSettingsSection {...props} />
      <PortsSettings {...props} />
    </div>
  );
}

export function ServerAgentPage() {
  const docker = useDocker();
  const { activeServer, statusByServer } = useServers();
  const { oneServer } = useInstance();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  const online = oneServer || statusByServer[activeServer.id] === "online";
  return <AgentSettings key={activeServer.id} server={activeServer} online={online} />;
}

// DomainsPage is the Domains page of one server: the ingress settings on
// top, the domains below while ingress is on (an agent that doesn't report
// the setting: while it runs).
function DomainsPage({ server, online, docker }: { server: Server; online: boolean; docker: Docker }) {
  const props = useSectionProps(server, online);
  const stored = props.state.answer?.settings.ingress;
  const listed = stored ? stored.enabled : !!server.features?.ingress;
  return <DomainsSettings docker={docker} listed={listed} top={<IngressSettingsSection {...props} />} />;
}

export function ServerDomainsPage() {
  const docker = useDocker();
  const { activeServer, statusByServer } = useServers();
  const { oneServer } = useInstance();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  const online = oneServer || statusByServer[activeServer.id] === "online";
  return <DomainsPage key={activeServer.id} server={activeServer} online={online} docker={docker} />;
}

export function ServerStoragesPage() {
  const docker = useDocker();
  const { activeServer } = useServers();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  return <StoragesSettings key={activeServer.id} docker={docker} />;
}

// ServerDockerPage is the server's Docker resources (registries, networks,
// volumes); it starts over on another server.
export function ServerDockerPage() {
  const docker = useDocker();
  const { activeServer } = useServers();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  return <DockerSettings key={activeServer.id} docker={docker} />;
}

// ServerRecoveryKeysPage is Settings → Server → Recovery keys.
export function ServerRecoveryKeysPage() {
  const docker = useDocker();
  const { activeServer, statusByServer } = useServers();
  const { oneServer } = useInstance();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  const online = oneServer || statusByServer[activeServer.id] === "online";
  return <RecoveryKeysSettings key={activeServer.id} server={activeServer} online={online} />;
}
