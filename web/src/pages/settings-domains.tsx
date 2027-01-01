import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Globe, Plus } from "lucide-react";
import { Link } from "react-router-dom";
import { toast } from "sonner";

import { AppLinks } from "@/components/app-links";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { DomainDialog } from "@/components/domain-dialog";
import { EmptyState } from "@/components/empty-state";
import { ListPlaceholder } from "@/components/list-placeholder";
import { PageHeader } from "@/components/page-header";
import { RowMenu } from "@/components/row-menu";
import { Row, RowList, Section } from "@/components/section";
import { StatusDot } from "@/components/status";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { useApps } from "@/context/use-apps";
import type { Docker, DomainCreated } from "@/context/use-docker";
import { useServers } from "@/context/use-servers";
import { useCloudflareAccount } from "@/hooks/use-cloudflare-account";
import { useNow } from "@/hooks/use-now";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { accessWords } from "@/lib/cloudflare";
import { serverCloudflareDomains } from "@/lib/cloudflare-domains";
import { expiryNote, TLS_MODES, type Domain } from "@/lib/domains";
import { returnFocusTo } from "@/lib/focus";
import { settingsPath } from "@/lib/routes";

const byName = (a: Domain, b: Domain) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0);

// toastResult reports a domain change: success, or a warning when the proxy
// reload that applied it reported problems (the change itself is stored).
function toastResult(done: string, warnings: string[]) {
  if (warnings.length > 0) {
    toast.warning(`${done}, but the proxy reported a problem`, {
      // One line each (toast descriptions keep newlines: index.css).
      description: warnings.join("\n"),
    });
  } else {
    toast.success(done);
  }
}

// DomainsSettings is Settings → Server → Domains: the ingress settings
// (top), then the names apps on this server may use, each with its HTTPS
// state, its certificate's end when it is near or past, and the apps using
// it. Add, edit and remove from here; these are listed only while ingress is
// on (listed). The connected Cloudflare account's domains share the list,
// labelled and read-only, ingress or not: a tunnel needs none.
export function DomainsSettings({ docker, top, listed = true }: { docker: Docker; top?: ReactNode; listed?: boolean }) {
  const { apps } = useApps();
  const { activeServer, activeServerId } = useServers();
  const { connection } = useCloudflareAccount();
  const fromCloudflare = useMemo(
    () => serverCloudflareDomains(connection, activeServerId, Boolean(activeServer?.features?.tunnel)),
    [connection, activeServerId, activeServer],
  );
  // Certificates run out while the page stays open: the notes follow the clock.
  const now = useNow();
  const [items, setItems] = useState<Domain[] | null>(null);
  const [loading, setLoading] = useState(true);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [replace, setReplace] = useState<Domain | null>(null);
  const [dialogKey, setDialogKey] = useState(0);
  const removal = useConfirmTarget<Domain>();
  // The dialogs have no trigger of their own: focus goes back to what
  // opened them, or to Add domain when that left with its row.
  const opener = useRef<HTMLElement | null>(null);
  const addButton = useRef<HTMLButtonElement | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      setItems(await docker.listDomains());
    } catch (e) {
      toast.error("Couldn't load domains", { description: e instanceof Error ? e.message : undefined });
    } finally {
      setLoading(false);
    }
  }, [docker]);

  useEffect(() => {
    if (listed) void load();
  }, [load, listed]);

  // A create or delete answers with what changed, so the list is patched in
  // place rather than listed again (Refresh does that).
  const saved = ({ domain, warnings }: DomainCreated) => {
    toastResult(replace ? "Domain updated" : "Domain added", warnings);
    setItems((prev) => [...(prev ?? []).filter((d) => d.name !== domain.name), domain].sort(byName));
  };

  const remove = async (name: string) => {
    try {
      toastResult("Domain removed", await docker.deleteDomain(name));
      setItems((prev) => prev && prev.filter((d) => d.name !== name));
    } catch (e) {
      // A host only this name covers: the agent's message names the apps.
      toast.error("Couldn't remove domain", { description: e instanceof Error ? e.message : undefined });
      throw e;
    }
  };

  const names = useMemo(() => new Map(apps.map((a) => [a.id, a.name])), [apps]);

  const openDialog = (row: Domain | null, from: HTMLElement | null) => {
    opener.current = from;
    setReplace(row);
    setDialogKey((k) => k + 1);
    setDialogOpen(true);
  };

  // What the list holds of this server's own domains: none while ingress is off.
  const own = listed ? (items ?? []) : [];
  const rows = own.length + fromCloudflare.length > 0 ? (
    <RowList label="Domains">
      {own.map((d) => {
        const note = expiryNote(d, new Date(now));
        return (
          <Row
            key={d.name}
            // Names wrap rather than truncate: the suffix is the part that matters.
            title={<span className="whitespace-normal font-mono [overflow-wrap:anywhere]">{d.name}</span>}
            description={
              <span className="flex flex-wrap gap-x-2">
                <span>{TLS_MODES[d.tls].state}</span>
                {note ? (
                  <span
                    title={d.issuer ? `Issued by ${d.issuer}` : undefined}
                    className="inline-flex items-center gap-1.5 font-medium text-foreground"
                  >
                    <StatusDot tone={note.expired ? "bad" : "warn"} />
                    {note.text}
                  </span>
                ) : null}
              </span>
            }
            meta={<AppLinks ids={d.apps ?? []} names={names} />}
            actions={
              <RowMenu
                label={`Actions for ${d.name}`}
                items={[
                  { label: "Edit", onSelect: (trigger) => openDialog(d, trigger) },
                  {
                    label: "Remove",
                    destructive: true,
                    onSelect: (trigger) => {
                      opener.current = trigger;
                      removal.ask(d);
                    },
                  },
                ]}
              />
            }
          />
        );
      })}
      {fromCloudflare.map((d) => (
        <Row
          key={"cloudflare/" + d.name}
          title={
            <span className="flex flex-wrap items-center gap-x-2 gap-y-1">
              <span className="whitespace-normal font-mono [overflow-wrap:anywhere]">{d.name}</span>
              <Badge variant="secondary">Cloudflare</Badge>
            </span>
          }
          description={
            <span className="whitespace-normal">
              {d.active ? "HTTPS by Cloudflare, through the tunnel" : "Not active at Cloudflare yet, so nothing can be published on it."}
            </span>
          }
          meta={<AppLinks ids={d.apps} names={names} />}
        />
      ))}
    </RowList>
  ) : null;
  const list = (
    <div className="space-y-3">
      {listed && items === null ? (
        <ListPlaceholder loading={loading} failed="Couldn't load domains." onRetry={() => void load()} />
      ) : null}
      {rows ?? (items !== null ? (
        <EmptyState icon={Globe} title="No domains yet. Add one, like *.example.com, before giving an app an address." />
      ) : null)}
    </div>
  );
  const words = accessWords(connection ?? { auth: "" });
  const note =
    fromCloudflare.length > 0 ? (
      <>
        {connection?.state === "unauthorized"
          ? `${words.refused} Nothing new can be published on its domains. ${words.renew} in `
          : "Those labelled Cloudflare come from the connected account. Manage them in "}
        <Link to={settingsPath("cloudflare")} className="font-medium text-foreground underline underline-offset-4">
          Cloudflare settings
        </Link>
        .
      </>
    ) : undefined;

  const deleteApps = removal.target?.apps ?? [];

  return (
    <div className="space-y-6">
      <PageHeader
        title="Domains"
        subtitle="Addresses apps on this server can use, and how HTTPS works for each."
        actions={
          listed ? (
            <Button ref={addButton} onClick={(e) => openDialog(null, e.currentTarget)}>
              <Plus className="size-4" /> Add domain
            </Button>
          ) : null
        }
      />
      {top}
      {!listed && fromCloudflare.length === 0 ? null : (
        <Section title="Your domains" description={note}>
          {list}
        </Section>
      )}
      <DomainDialog
        key={dialogKey}
        docker={docker}
        open={dialogOpen}
        replace={replace}
        returnFocus={opener}
        onOpenChange={setDialogOpen}
        onSaved={saved}
      />
      <ConfirmDialog
        open={removal.open}
        onOpenChange={removal.onOpenChange}
        title="Remove this domain?"
        description={
          <>
            Apps on this server will no longer be able to use{" "}
            <code className="font-mono [overflow-wrap:anywhere] text-foreground">{removal.target?.name}</code>.
            {deleteApps.length > 0 ? (
              <>
                {" "}
                It's used by{" "}
                <span className="font-medium text-foreground">
                  {deleteApps.map((id) => names.get(id) ?? "an app").join(", ")}
                </span>
                : remove those addresses first, unless another domain on this server covers them.
              </>
            ) : null}
          </>
        }
        confirmLabel="Remove domain"
        pendingLabel="Removing…"
        onCloseAutoFocus={returnFocusTo(opener, addButton)}
        onConfirm={() => (removal.target ? remove(removal.target.name) : undefined)}
      />
    </div>
  );
}
