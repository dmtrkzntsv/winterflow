import { useState, type ReactNode } from "react";
import { Navigate, useNavigate } from "react-router-dom";
import { ExternalLink } from "lucide-react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { Disclosure } from "@/components/disclosure";
import { PageHeader } from "@/components/page-header";
import { CommandsSettings } from "@/components/server-settings/commands-settings";
import { Section } from "@/components/section";
import { StatusPill } from "@/components/status";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { apiBase, isStandalone } from "@/config";
import { useDocker, type Docker } from "@/context/use-docker";
import { useServers } from "@/context/use-servers";
import { createJsonClient, jsonPost } from "@/lib/api";
import { buildReenrollCommand } from "@/lib/install-command";
import { serverSettingsPath } from "@/lib/routes";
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
// API has no latest-version lookup yet).
function AgentUpdate({ docker, running }: { docker: Docker; running: string }) {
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
    </Section>
  );
}

// RemoveServer takes the server out of Winterflow (distributed only: the
// standalone build's one server is the process itself).
function RemoveServer({ id, name }: { id: string; name: string }) {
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
        Disconnects this server from Winterflow. Its apps keep running on the machine.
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
          <>
            The server disconnects at once. Its apps disappear from Winterflow but keep running on the machine. To
            connect it again, run the installer on it with --reenroll:
            <code data-testid="reenroll-command" className="mt-2 block select-all break-all font-mono text-xs">
              {buildReenrollCommand(apiBase)}
            </code>
          </>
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
// the API has no rename), the limits of app commands (an agent that runs
// them) and the agent update.
export function ServerGeneralPage() {
  const docker = useDocker();
  const { activeServer, statusByServer } = useServers();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  const caps = activeServer.capabilities ?? {};
  const status = serverStatus({
    liveness: statusByServer[activeServer.id],
    lastSeenAt: activeServer.lastSeenAt,
    standalone: isStandalone,
  });
  return (
    <div className="space-y-8">
      <PageHeader title="Overview" subtitle="This server and the agent that runs it." />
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
      {activeServer.features?.exec ? (
        <CommandsSettings
          key={`commands-${activeServer.id}`}
          serverId={activeServer.id}
          online={isStandalone || statusByServer[activeServer.id] === "online"}
          canSave={!!activeServer.features?.settings}
        />
      ) : null}
      <AgentUpdate key={activeServer.id} docker={docker} running={caps.version ?? ""} />
      {isStandalone ? null : <RemoveServer key={`remove-${activeServer.id}`} id={activeServer.id} name={activeServer.name} />}
    </div>
  );
}

// ServerDomainsPage configures the embedded ingress. A server without it
// (switched to from another server's Domains page, or an old link) opens
// its General page instead.
export function ServerDomainsPage() {
  const docker = useDocker();
  const { activeServer } = useServers();
  if (!docker.hasServer || !activeServer) return <NoServer />;
  if (!activeServer.features?.ingress) {
    return <Navigate replace to={serverSettingsPath(activeServer.id)} />;
  }
  return <DomainsSettings key={activeServer.id} docker={docker} />;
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
