import { useRef, useState, type ReactNode, type RefObject } from "react";
import { Link } from "react-router-dom";
import { CircleX, ExternalLink, KeyRound, RefreshCw } from "lucide-react";
import { toast } from "sonner";

import { ConnectForm, SecurityNote } from "@/components/cloudflare/connect-form";
import { DisconnectDialog } from "@/components/cloudflare/disconnect-dialog";
import { PublicationStatus } from "@/components/cloudflare/publication-status";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { InlineError } from "@/components/inline-error";
import { PageHeader } from "@/components/page-header";
import { EmptyNote, LoadError, PageSpinner } from "@/components/page-states";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { Row, RowList, Section } from "@/components/section";
import { ProblemList } from "@/components/server-settings/problem-list";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useServers } from "@/context/use-servers";
import { useActiveAlerts } from "@/hooks/use-alerts";
import { useAppNames } from "@/hooks/use-app-names";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { useNow } from "@/hooks/use-now";
import { activeTitle } from "@/lib/alert-text";
import { problemSection } from "@/lib/alerts";
import {
  CLOUDFLARE_DASHBOARD_URL,
  refreshDomains,
  releaseHostname,
  replaceRecords,
  retryTunnel,
  useCloudflareConnection,
  type CloudflareConnection,
  type Publication,
} from "@/lib/cloudflare";
import { focusHeading } from "@/lib/focus";
import { appPath } from "@/lib/routes";
import type { Problem } from "@/lib/server-settings";
import { relativeTime } from "@/lib/utils";

const errorText = (e: unknown) => (e instanceof Error ? e.message : undefined);

// TunnelProblems are what the organization's servers report about their
// tunnels (an Inbox entry of theirs opens this page), each with its server.
function TunnelProblems() {
  const { data } = useActiveAlerts();
  const problems = data
    .filter((a) => problemSection(a.metric) === "tunnel")
    .map(
      (a): Problem => ({
        id: `${a.server_id}/${a.problem_id ?? ""}`,
        section: "tunnel",
        severity: a.severity === "warning" ? "warning" : "error",
        message: `${a.server_name}: ${activeTitle(a)}`,
      }),
    );
  return <ProblemList problems={problems} section="tunnel" />;
}

// LeftAtCloudflare lists what a forced disconnect left behind. Winterflow
// has forgotten it, so the list stays until the person dismisses it.
function LeftAtCloudflare({ left, onDismiss }: { left: string[]; onDismiss: () => void }) {
  return (
    <Section
      title="Remove these at Cloudflare"
      description="Winterflow couldn't remove them and has forgotten them. This list is gone once you leave the page."
      className="rounded-xl border border-status-warn/40 bg-status-warn/5 p-4"
      actions={
        <Button size="sm" variant="outline" onClick={onDismiss}>
          Dismiss
        </Button>
      }
    >
      <ul aria-label="Left at Cloudflare" className="space-y-1 font-mono text-xs [overflow-wrap:anywhere]">
        {left.map((l) => (
          <li key={l}>{l}</li>
        ))}
      </ul>
      <a
        href={CLOUDFLARE_DASHBOARD_URL}
        target="_blank"
        rel="noreferrer"
        className="inline-flex min-h-8 items-center gap-1 text-sm font-medium underline underline-offset-4"
      >
        Open Cloudflare
        <ExternalLink className="size-3.5" aria-hidden />
      </a>
    </Section>
  );
}

// NoKey stands in for the token form without ENCRYPTION_KEY.
function NoKey() {
  return (
    <EmptyNote>
      Winterflow stores the Cloudflare token encrypted and needs a key for that. Set <code className="font-mono text-foreground">ENCRYPTION_KEY</code>{" "}
      in Winterflow's configuration to a long random value, restart Winterflow, then come back here.
    </EmptyNote>
  );
}

function Domains({ connection, onRefreshed }: { connection: CloudflareConnection; onRefreshed: () => Promise<void> }) {
  const now = useNow();
  const [busy, setBusy] = useState(false);
  const refresh = async () => {
    setBusy(true);
    try {
      await refreshDomains();
    } catch (e) {
      toast.error("Couldn't read the domains", { description: errorText(e) });
    }
    // Also after a failure: it may have shown that the token is refused.
    await onRefreshed();
    setBusy(false);
  };
  return (
    <Section
      title="Domains"
      description={connection.zones_at ? `Read from Cloudflare ${relativeTime(new Date(connection.zones_at), now)}.` : undefined}
      actions={
        connection.state !== "disconnecting" ? (
          <Button size="sm" variant="outline" disabled={busy} onClick={() => void refresh()}>
            {busy ? <Spinner className="size-4" aria-hidden /> : <RefreshCw className="size-4" aria-hidden />}
            {busy ? "Refreshing…" : "Refresh"}
          </Button>
        ) : null
      }
    >
      {connection.zones.length > 0 ? (
        <RowList label="Domains">
          {connection.zones.map((z) => (
            <Row
              key={z.id}
              title={<span className="whitespace-normal font-mono [overflow-wrap:anywhere]">{z.name}</span>}
              description={
                z.status === "active" ? undefined : (
                  <span className="whitespace-normal">Not active at Cloudflare yet, so nothing can be published on it.</span>
                )
              }
            />
          ))}
        </RowList>
      ) : (
        <EmptyNote>The token sees no domain. Add one to the Cloudflare account, then refresh.</EmptyNote>
      )}
    </Section>
  );
}

function PublishedAddresses({
  connection,
  reload,
  opener,
  onClosed,
}: {
  connection: CloudflareConnection;
  reload: () => Promise<void>;
  // opener is told what opened the dialog, for onClosed to give the focus
  // back (its row may be gone).
  opener: RefObject<HTMLElement | null>;
  onClosed: (e: Event) => void;
}) {
  const { servers } = useServers();
  const names = useAppNames(connection.publications.map((p) => p.server_id));
  const release = useConfirmTarget<Publication>();
  const { publications } = connection;
  const active = connection.state === "active";

  const confirmRelease = async (p: Publication) => {
    try {
      await releaseHostname(p.hostname);
    } catch (e) {
      toast.error("Couldn't release the address", { description: errorText(e) });
      throw e;
    }
    await reload();
  };

  const place = (p: Publication): ReactNode => {
    const app = names.get(p.app_id);
    const server = servers.find((s) => s.id === p.server_id)?.name;
    return (
      <>
        {app ? (
          <Link to={appPath(p.server_id, p.app_id, "configuration")} className="font-medium text-foreground underline-offset-4 hover:underline">
            {app}
          </Link>
        ) : (
          // The names may still be on their way, or their read failed.
          (p.releasable ? "No app" : "An app")
        )}
        {server ? ` on ${server}` : null}
      </>
    );
  };

  return (
    <Section title="Published addresses">
      {publications.length > 0 ? (
        <RowList label="Published addresses">
          {publications.map((p) => (
            <Row
              key={p.hostname}
              title={
                p.status === "live" ? (
                  <a
                    href={`https://${p.hostname}`}
                    target="_blank"
                    rel="noreferrer"
                    className="whitespace-normal font-mono underline-offset-4 [overflow-wrap:anywhere] hover:underline"
                  >
                    {p.hostname}
                  </a>
                ) : (
                  <span className="whitespace-normal font-mono [overflow-wrap:anywhere]">{p.hostname}</span>
                )
              }
              description={place(p)}
              detail={
                <PublicationStatus
                  publication={p}
                  onReplace={
                    active
                      ? async (records) => {
                          await replaceRecords(p.server_id, p.hostname, records);
                          await reload();
                        }
                      : undefined
                  }
                  // A refused token stops everything: trying again needs a new one.
                  onRetry={
                    active || connection.state === "disconnecting"
                      ? async () => {
                          await retryTunnel(p.server_id);
                          await reload();
                        }
                      : undefined
                  }
                />
              }
              actions={
                p.releasable ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label={`Release ${p.hostname}`}
                    onClick={(e) => {
                      opener.current = e.currentTarget;
                      release.ask(p);
                    }}
                  >
                    Release
                  </Button>
                ) : null
              }
            />
          ))}
        </RowList>
      ) : (
        <EmptyNote>
          Nothing is published yet. Open an app, go to Configuration, and add an address reached through Cloudflare Tunnel.
        </EmptyNote>
      )}
      <ConfirmDialog
        open={release.open}
        onOpenChange={release.onOpenChange}
        title="Release this address?"
        description={
          <>
            No app on its server uses <span className="font-medium text-foreground [overflow-wrap:anywhere]">{release.target?.hostname}</span> any
            more. Winterflow removes its DNS record, and you can use the address for another app.
          </>
        }
        confirmLabel="Release"
        pendingLabel="Releasing…"
        onCloseAutoFocus={onClosed}
        onConfirm={() => (release.target ? confirmRelease(release.target) : undefined)}
      />
    </Section>
  );
}

// SettingsCloudflarePage is Settings → Organization → Cloudflare: connect an
// account with an API token, then its domains, every address published
// through it, and disconnecting. What the servers' tunnels report as wrong
// is on top whatever the connection's state.
export default function SettingsCloudflarePage() {
  const { connection, error, reload } = useCloudflareConnection();
  const [replacing, setReplacing] = useState(false);
  const [left, setLeft] = useState<string[]>([]);
  const disconnecting = useConfirmTarget<CloudflareConnection>();
  const content = useRef<HTMLDivElement>(null);

  // focusPage keeps the keyboard's place: what had the focus may be gone
  // (the form once connected, a button of the state that ended), and then
  // the first heading of what is there now takes it.
  const focusPage = () =>
    requestAnimationFrame(() => {
      const at = document.activeElement;
      if (!at || at === document.body) focusHeading(content.current);
    });
  // closed is the same for a dialog: focus goes back to its opener if it
  // is still there.
  const opener = useRef<HTMLElement | null>(null);
  const closed = (e: Event) => {
    e.preventDefault();
    if (opener.current?.isConnected) opener.current.focus();
    else focusHeading(content.current);
  };

  const replaceButton = (
    <Button
      size="sm"
      variant="outline"
      onClick={(e) => {
        opener.current = e.currentTarget;
        setReplacing(true);
      }}
    >
      <KeyRound className="size-4" aria-hidden />
      Replace token
    </Button>
  );

  const account = (c: CloudflareConnection) => (
    <Section
      title="Account"
      actions={
        <>
          {c.can_connect ? replaceButton : null}
          {c.state !== "disconnecting" ? (
            <Button
              size="sm"
              variant="outline"
              onClick={(e) => {
                opener.current = e.currentTarget;
                disconnecting.ask(c);
              }}
            >
              Disconnect
            </Button>
          ) : null}
        </>
      }
    >
      <div className="space-y-3">
        <p className="text-sm">
          Connected to <span className="font-medium [overflow-wrap:anywhere]">{c.account_name}</span>
        </p>
        {c.state === "disconnecting" ? (
          <div role="status" className="flex items-start gap-2 rounded-xl border bg-muted/30 px-4 py-2.5 text-sm">
            <Spinner className="mt-0.5 size-4 shrink-0" aria-hidden />
            <div className="space-y-1">
              <p className="font-medium">Disconnecting…</p>
              <p className="text-muted-foreground">
                Winterflow is removing the tunnels and DNS records it made. This can take a few minutes, and you can leave this page.
              </p>
            </div>
          </div>
        ) : null}
        {c.error || c.state === "unauthorized" ? (
          <div className="flex items-start gap-2 rounded-xl border border-status-bad/40 bg-status-bad/5 px-4 py-2.5 text-sm">
            <CircleX className="mt-0.5 size-4 shrink-0 text-status-bad" aria-hidden />
            <div className="min-w-0 space-y-1 [overflow-wrap:anywhere]">
              <p>{c.error || "Cloudflare no longer accepts the token."}</p>
              {c.state === "unauthorized" ? (
                <p className="text-muted-foreground">Addresses that are live stay live. Replace the token to change anything.</p>
              ) : c.state === "disconnecting" ? (
                <p className="text-muted-foreground">
                  Winterflow keeps trying. If the token no longer works, replace it: that also stops the disconnect, so disconnect again
                  afterwards.
                </p>
              ) : null}
            </div>
          </div>
        ) : null}
        {c.can_connect ? null : <NoKey />}
        <SecurityNote />
      </div>
    </Section>
  );

  let body: ReactNode;
  if (!connection) {
    body = error ? <LoadError message={error} onRetry={() => void reload()} /> : <PageSpinner />;
  } else {
    const c = connection;
    body = (
      <>
        {error ? <InlineError>Couldn't read the connection again: {error}</InlineError> : null}
        {left.length > 0 ? (
          <LeftAtCloudflare
            left={left}
            onDismiss={() => {
              setLeft([]);
              focusPage();
            }}
          />
        ) : null}
        {c.connected ? (
          <>
            {account(c)}
            <Domains connection={c} onRefreshed={reload} />
          </>
        ) : (
          <Section
            title="Connect your account"
            description="Winterflow connects each server to Cloudflare through a tunnel and adds the DNS records. You don't open any port."
          >
            {c.can_connect ? (
              <div className="max-w-xl space-y-5">
                <SecurityNote />
                <ConnectForm
                  submitLabel="Connect"
                  onConnected={async () => {
                    setLeft([]);
                    await reload();
                    focusPage();
                  }}
                />
              </div>
            ) : (
              <NoKey />
            )}
          </Section>
        )}
        {c.connected || c.publications.length > 0 ? (
          <PublishedAddresses connection={c} reload={reload} opener={opener} onClosed={closed} />
        ) : null}
      </>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader title="Cloudflare" subtitle="Publish apps on your own domains through Cloudflare Tunnel." />
      <TunnelProblems />
      <div ref={content} className="space-y-6">
        {body}
      </div>
      <ResponsiveDialog
        open={replacing}
        onOpenChange={setReplacing}
        title="Replace the token"
        description="The new token must be for the same Cloudflare account and see every domain in use."
        onCloseAutoFocus={closed}
      >
        <ConnectForm
          submitLabel="Replace token"
          onConnected={async () => {
            await reload();
            setReplacing(false);
          }}
          onCancel={() => setReplacing(false)}
        />
      </ResponsiveDialog>
      <DisconnectDialog
        connection={disconnecting.target}
        open={disconnecting.open}
        onOpenChange={disconnecting.onOpenChange}
        onCloseAutoFocus={closed}
        onDisconnected={async (list) => {
          setLeft(list);
          await reload();
        }}
      />
    </div>
  );
}
