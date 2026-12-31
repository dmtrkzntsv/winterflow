import { useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from "react";
import { Link } from "react-router-dom";
import { CircleX, Copy, ExternalLink, KeyRound, RefreshCw } from "lucide-react";
import { toast } from "sonner";

import { ConnectAccount } from "@/components/cloudflare/connect-account";
import { SecurityNote } from "@/components/cloudflare/connect-form";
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
import { useCloudflareReturn } from "@/hooks/use-cloudflare-return";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { useNow } from "@/hooks/use-now";
import { activeTitle } from "@/lib/alert-text";
import { problemSection } from "@/lib/alerts";
import {
  accessWords,
  CLOUDFLARE_DASHBOARD_URL,
  publicationInfo,
  refreshDomains,
  releaseHostname,
  replaceRecords,
  retryTunnel,
  useCloudflareConnection,
  type CloudflareConnection,
  type Publication,
} from "@/lib/cloudflare";
import { copyText } from "@/lib/clipboard";
import { focusHeading } from "@/lib/focus";
import { appPath, appsPath } from "@/lib/routes";
import type { Problem } from "@/lib/server-settings";
import { relativeTime } from "@/lib/utils";

const errorText = (e: unknown) => (e instanceof Error ? e.message : undefined);

const sharedKey = (p: Publication) => `${p.server_id}/${p.error}`;

// saidByAccount: the error of refused access, which the account box says.
const saidByAccount = (c: CloudflareConnection, p: Publication) =>
  c.state === "unauthorized" && /^Cloudflare no longer accepts (the stored API token|Winterflow's access)/.test(p.error);

// sharedErrors are the errors that several addresses of one server carry (its
// connector doesn't start, say), with those addresses: the page says each
// once, not in every row.
function sharedErrors(c: CloudflareConnection | null): Map<string, Publication[]> {
  const groups = new Map<string, Publication[]>();
  for (const p of c?.publications ?? []) {
    if (!p.error || p.status === "live" || (c && saidByAccount(c, p))) continue;
    groups.set(sharedKey(p), [...(groups.get(sharedKey(p)) ?? []), p]);
  }
  return new Map([...groups].filter(([, ps]) => ps.length > 1));
}

// TunnelProblems are what is wrong with a whole server's tunnel: the errors
// its addresses share, naming them, with one Retry, and what the server
// reports itself (an Inbox entry of its opens this page). The same text is
// said once.
function TunnelProblems({ shared, onRetry }: { shared: Map<string, Publication[]>; onRetry?: (serverId: string) => Promise<void> }) {
  const { data } = useActiveAlerts();
  const { servers } = useServers();
  const [busy, setBusy] = useState(false);
  const nameOf = (id: string) => servers.find((s) => s.id === id)?.name ?? "A server";
  const errors = [...shared].map(
    ([key, [p]]): Problem => ({ id: key, section: "tunnel", severity: "error", message: `${nameOf(p.server_id)}: ${p.error}` }),
  );
  const said = new Set(errors.map((e) => e.message));
  const reported = data
    .filter((a) => problemSection(a.metric) === "tunnel")
    .map(
      (a): Problem => ({
        id: `${a.server_id}/${a.problem_id ?? ""}`,
        section: "tunnel",
        severity: a.severity === "warning" ? "warning" : "error",
        message: `${a.server_name}: ${activeTitle(a)}`,
      }),
    )
    .filter((p) => !said.has(p.message));

  const retry = async (serverId: string) => {
    setBusy(true);
    try {
      await onRetry?.(serverId);
    } catch (e) {
      toast.error("Couldn't try again", { description: errorText(e) });
    } finally {
      setBusy(false);
    }
  };
  return (
    <ProblemList
      problems={[...errors, ...reported]}
      section="tunnel"
      action={(problem) => {
        const about = shared.get(problem.id);
        if (!about) return null;
        const serverId = about[0].server_id;
        return (
          <div className="space-y-2">
            <p className="text-xs text-muted-foreground [overflow-wrap:anywhere]">Addresses: {about.map((p) => p.hostname).join(", ")}</p>
            {onRetry ? (
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                aria-label={`Retry ${nameOf(serverId)}`}
                onClick={() => void retry(serverId)}
              >
                Retry
              </Button>
            ) : null}
          </div>
        );
      }}
    />
  );
}

// LeftAtCloudflare lists what a forced disconnect left behind. Winterflow
// has forgotten it, so the list stays until the person dismisses it.
function LeftAtCloudflare({ left, onDismiss }: { left: string[]; onDismiss: () => void }) {
  const copy = async () => {
    try {
      await copyText(left.join("\n"));
      toast.success("List copied");
    } catch {
      toast.error("Couldn't copy the list", { description: "Select it and copy it yourself." });
    }
  };
  return (
    <Section
      title="Remove these at Cloudflare"
      description="Winterflow couldn't remove them. It doesn't keep this list: copy it before you leave the page."
      className="rounded-xl border border-status-warn/40 bg-status-warn/5 p-4"
      actions={
        <>
          <Button size="sm" variant="outline" onClick={() => void copy()}>
            <Copy className="size-4" aria-hidden />
            Copy list
          </Button>
          <Button size="sm" variant="outline" onClick={onDismiss}>
            Dismiss
          </Button>
        </>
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

// NoKey stands in for the token form without ENCRYPTION_KEY. stored: there
// is a connection already, whose token or access only its own key opens.
function NoKey({ stored }: { stored?: CloudflareConnection }) {
  const name = <code className="font-mono text-foreground">ENCRYPTION_KEY</code>;
  if (stored) {
    return (
      <EmptyNote>
        Winterflow can't read the stored {accessWords(stored).stored} without its key. Put the previous {name} back in Winterflow's configuration
        and restart Winterflow. If you no longer have it, set a new one, restart Winterflow, then {accessWords(stored).renew.toLowerCase()} here.
      </EmptyNote>
    );
  }
  return (
    <EmptyNote>
      Winterflow stores the Cloudflare token encrypted and needs a key for that. Set {name} in Winterflow's configuration to a long random value, restart Winterflow, then come back here.
    </EmptyNote>
  );
}

// summaryOf is what a screen reader hears when something changes: the
// connection, and how many addresses are in which state.
function summaryOf(c: CloudflareConnection | null): string {
  if (!c) return "";
  const parts: string[] = [];
  if (c.state === "disconnecting") {
    parts.push(c.error ? "Disconnecting from Cloudflare failed, Winterflow keeps trying." : "Disconnecting from Cloudflare.");
  } else if (c.state === "unauthorized") {
    parts.push(accessWords(c).refused);
  } else if (!c.connected) {
    parts.push("Cloudflare is not connected.");
  }
  const counts = new Map<string, number>();
  for (const p of c.publications) {
    const { label } = publicationInfo(p.status);
    counts.set(label, (counts.get(label) ?? 0) + 1);
  }
  if (counts.size > 0) parts.push(`Published addresses: ${[...counts].map(([label, n]) => `${label} ${n}`).join(", ")}.`);
  return parts.join(" ");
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
        <EmptyNote>Winterflow sees no domain in the account. Add one at Cloudflare, then refresh.</EmptyNote>
      )}
    </Section>
  );
}

function PublishedAddresses({
  connection,
  shared,
  reload,
  opener,
  onClosed,
}: {
  connection: CloudflareConnection;
  // shared are the errors the page says on top.
  shared: Map<string, Publication[]>;
  reload: () => Promise<void>;
  // opener is told what opened the dialog, for onClosed to give the focus
  // back (its row may be gone).
  opener: RefObject<HTMLElement | null>;
  onClosed: (e: Event) => void;
}) {
  const { servers, activeServerId } = useServers();
  const appsServer = activeServerId ?? servers[0]?.id;
  const release = useConfirmTarget<Publication>();
  const { publications } = connection;
  // An address is known before its new app is; one without an app has none.
  const sought = useMemo(() => publications.filter((p) => !p.releasable).map((p) => p.app_id), [publications]);
  const names = useAppNames(publications.map((p) => p.server_id), sought);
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
          (p.releasable ? "No app reported" : "An app")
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
                  appName={names.get(p.app_id)}
                  errorShown={shared.has(sharedKey(p)) || saidByAccount(connection, p)}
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
          Nothing is published yet: open one of your{" "}
          {appsServer ? (
            <Link to={appsPath(appsServer)} className="font-medium text-foreground underline underline-offset-4">
              apps
            </Link>
          ) : (
            "apps"
          )}{" "}
          and add an address through Cloudflare Tunnel in its configuration.
        </EmptyNote>
      )}
      <ConfirmDialog
        open={release.open}
        onOpenChange={release.onOpenChange}
        title="Release this address?"
        description={
          <>
            {servers.find((s) => s.id === release.target?.server_id)?.name ?? "The server"} hasn't reported an app with the address{" "}
            <span className="font-medium text-foreground [overflow-wrap:anywhere]">{release.target?.hostname}</span>. If you have just
            saved one, give it a few minutes first. Winterflow removes the address's DNS record, and you can use the address for another
            app.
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
// account at Cloudflare or with an API token, then its domains, every address published
// through it, and disconnecting. What the servers' tunnels report as wrong
// is on top whatever the connection's state.
export default function SettingsCloudflarePage() {
  const { connection, error, reload } = useCloudflareConnection();
  const [replacing, setReplacing] = useState(false);
  const [checking, setChecking] = useState(false);
  const [left, setLeft] = useState<string[]>([]);
  const [disconnecting, setDisconnecting] = useState(false);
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

  // The page may be where a sign-in at Cloudflare comes back to. An account
  // that is connected already is replaced, in the dialog.
  const back = useCloudflareReturn(async () => {
    await reload();
    setReplacing(false);
    focusPage();
  });
  const [arrived, setArrived] = useState(false);
  if (connection && !arrived) {
    setArrived(true);
    if (connection.connected && (back.phase === "back" || back.error)) setReplacing(true);
  }
  const began = useRef(false);
  useEffect(() => {
    if (!connection || began.current) return;
    began.current = true;
    if (back.phase === "back") void back.connect();
  }, [connection, back]);
  // byToken: a token is all there is, and all there was.
  const byToken = !connection?.can_oauth && connection?.auth !== "oauth";
  const accountName = connection?.account_name || "the same Cloudflare account";

  const shared = sharedErrors(connection);
  // A refused token stops everything: trying again needs a new one.
  const retryServer = async (serverId: string) => {
    await retryTunnel(serverId);
    await reload();
    focusPage();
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
      {byToken ? "Replace token" : "Connect again"}
    </Button>
  );

  const account = (c: CloudflareConnection) => (
    <Section
      title="Account"
      actions={
        <>
          {c.can_connect ? replaceButton : null}
          {/* Not while a disconnect gets on; one that fails can be ended by hand. */}
          {c.state !== "disconnecting" || c.error ? (
            <Button
              size="sm"
              variant="outline"
              onClick={(e) => {
                opener.current = e.currentTarget;
                setDisconnecting(true);
              }}
            >
              {c.state === "disconnecting" ? "Disconnect anyway" : "Disconnect"}
            </Button>
          ) : null}
        </>
      }
    >
      <div className="space-y-3">
        <p className="text-sm">
          {c.state === "disconnecting" ? "Disconnecting from" : "Connected to"}{" "}
          <span className="font-medium [overflow-wrap:anywhere]">{c.account_name}</span>
        </p>
        {c.state === "disconnecting" ? (
          <div className="flex items-start gap-2 rounded-xl border bg-muted/30 px-4 py-2.5 text-sm">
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
              <p>{c.error || accessWords(c).refused}</p>
              {c.state === "unauthorized" ? (
                <p className="text-muted-foreground">Addresses that are live stay live. {accessWords(c).renew} to change anything.</p>
              ) : c.state === "disconnecting" ? (
                <p className="text-muted-foreground">
                  {/tries again/.test(c.error) ? null : "Winterflow keeps trying. "}
                  {c.auth === "oauth" ? "If Winterflow's access" : "If the token"} no longer works,{" "}
                  {byToken ? "replace it" : "connect again"}: that
                  also stops the disconnect, so disconnect again afterwards.
                </p>
              ) : null}
            </div>
          </div>
        ) : null}
        {c.can_connect ? null : <NoKey stored={c} />}
        {c.state === "disconnecting" ? null : <SecurityNote />}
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
                <ConnectAccount
                  oauth={c.can_oauth}
                  back={back}
                  submitLabel="Connect"
                  onConnected={async () => {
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
          <PublishedAddresses connection={c} shared={shared} reload={reload} opener={opener} onClosed={closed} />
        ) : null}
      </>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader title="Cloudflare" subtitle="Publish apps on your own domains through Cloudflare Tunnel." />
      {/* Always mounted, so a change of its text is announced. */}
      <p role="status" aria-label="Cloudflare status" className="sr-only">
        {summaryOf(connection)}
      </p>
      <TunnelProblems
        shared={shared}
        onRetry={connection?.state === "active" || connection?.state === "disconnecting" ? retryServer : undefined}
      />
      <div ref={content} className="space-y-6">
        {body}
      </div>
      <ResponsiveDialog
        open={replacing}
        onOpenChange={(open) => {
          if (!open && (checking || back.phase === "checking")) return;
          setReplacing(open);
          if (!open) back.clear();
        }}
        title={byToken ? "Replace the token" : "Connect again"}
        description={
          byToken
            ? `The new token must be for ${accountName} and see every domain in use.`
            : `Use ${accountName} again. Winterflow has to see every domain in use.`
        }
        onCloseAutoFocus={closed}
      >
        <ConnectAccount
          oauth={connection?.can_oauth ?? false}
          back={back}
          submitLabel={byToken ? "Replace token" : "Connect"}
          onConnected={async () => {
            await reload();
            setReplacing(false);
          }}
          onCancel={() => {
            setReplacing(false);
            back.clear();
          }}
          onBusyChange={setChecking}
        />
      </ResponsiveDialog>
      <DisconnectDialog
        connection={connection}
        open={disconnecting}
        onOpenChange={setDisconnecting}
        onCloseAutoFocus={closed}
        onDisconnected={async (list) => {
          // Winterflow has forgotten the earlier ones too: only Dismiss drops them.
          setLeft((before) => [...new Set([...before, ...list])]);
          await reload();
        }}
      />
    </div>
  );
}
