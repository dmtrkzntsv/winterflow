import { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { Archive, ArchiveRestore, ArrowRight, Inbox as InboxIcon } from "lucide-react";
import { toast } from "sonner";

import { EventRow, FiringRow } from "@/components/alerts/inbox-rows";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { EmptyState } from "@/components/empty-state";
import { PageHeader } from "@/components/page-header";
import { RowList, Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { TabsContent } from "@/components/ui/tabs";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { UnderlineTabs } from "@/components/underline-tabs";
import { useServers } from "@/context/use-servers";
import { useAlertChannels } from "@/hooks/use-alert-channels";
import { useAlertEvents, type EventKindFilter } from "@/hooks/use-alert-events";
import { useInboxUnread } from "@/hooks/use-inbox-unread";
import { alertsPost, useActiveAlerts } from "@/hooks/use-alerts";
import { useNow } from "@/hooks/use-now";
import { useTabParam } from "@/hooks/use-tab-param";
import { groupByDay } from "@/lib/alert-text";
import { activeKey, type AlertEvent } from "@/lib/alerts";
import { newestOf, upToCutoff } from "@/lib/inbox";
import { CLOUD_NOTIFIES, useInstance } from "@/lib/instance";
import { settingsPath } from "@/lib/routes";

const ALL_SERVERS = "all";
const TABS = ["active", "archived"] as const;
type Tab = (typeof TABS)[number];
const SHOW: { value: EventKindFilter; label: string }[] = [
  { value: "all", label: "All" },
  { value: "fired", label: "Firing" },
  { value: "resolved", label: "Resolved" },
];
// EMPTY is what a filter with nothing in it says, on each tab.
const EMPTY: Record<Tab, Record<EventKindFilter, string>> = {
  active: {
    all: "Nothing in your inbox. You'll see alerts here when something needs attention.",
    fired: "Nothing is firing right now.",
    resolved: "No resolved alerts in your inbox.",
  },
  archived: {
    all: "Nothing archived. Archive an item once it is handled.",
    fired: "No archived firings.",
    resolved: "No archived resolutions.",
  },
};
// ARCHIVE_ALL names what Archive all takes, by the filters shown.
const ARCHIVE_ALL: Record<EventKindFilter, string> = {
  all: "Every item in your inbox",
  fired: "Every firing in your inbox",
  resolved: "Every resolution in your inbox",
};
const FILTER_ITEM =
  "h-10 min-w-0 rounded-md px-3 sm:h-[30px] text-xs font-medium text-muted-foreground hover:bg-transparent hover:text-foreground data-[state=on]:bg-background dark:data-[state=on]:bg-foreground/15 data-[state=on]:text-foreground data-[state=on]:shadow-sm";

// InboxPage is /inbox, org-wide (spec §5): what is firing now pinned on top,
// then the alert history grouped by day, newest first. Like twillingate's
// inbox it has no read state: the sidebar badge counts the items on Active.
// Filters: All / Firing / Resolved, and a server filter when there are
// several servers. Two tabs, Active and Archived (?show=archived): an item
// archives (or restores) with one click, for the whole organization, and
// Active has Archive all (what the filters show, up to the newest item
// listed) behind a confirmation. Archiving an event never ends its alert:
// what is firing now stays pinned on Active (Archived has no such section).
// Archived items leave the badge's count. The way to the notification
// settings is one link: in the header once a channel exists; without one, a
// prompt to add a channel (in the empty state when there is nothing to
// list, else under the header). A connected server's Inbox is its own: it has
// no channels, and a line says who sends the notifications.
export default function InboxPage() {
  const { servers } = useServers();
  const { connected } = useInstance();
  const [tab, setTab] = useTabParam<Tab>(TABS, "active", { param: "show" });
  const archived = tab === "archived";
  const [show, setShow] = useState<EventKindFilter>("all");
  // pending holds the ids of the archives and restores in flight.
  const [pending, setPending] = useState<ReadonlySet<string>>(new Set());
  // confirmAll is the newest item listed when Archive all was clicked: the
  // cutoff, so one that arrives while the confirmation is open stays.
  const [confirmAll, setConfirmAll] = useState<AlertEvent | null>(null);
  const [picked, setPicked] = useState(ALL_SERVERS);
  // The server filter exists with two servers or more; a picked server that
  // went away (or the filter disappearing) reads as all servers.
  const serverFilter = servers.length > 1;
  const serverId = serverFilter && servers.some((s) => s.id === picked) ? picked : null;
  const { events, hasMore, loading, error, loadMore, remove, reload } = useAlertEvents(show, serverId, archived);
  const { data: active } = useActiveAlerts(serverId);
  const now = useNow();
  const firing = archived || show === "resolved" ? [] : active;
  // reloadNow reads whatever list is shown when a move is answered, which
  // may be another tab's than the one it was made on.
  // A move also reads the sidebar's count again: the inbox notice reaches
  // only the browsers of the API process that handled the move.
  const { refresh: refreshCount } = useInboxUnread();
  const reloadNow = useRef(reload);
  useEffect(() => {
    reloadNow.current = () => {
      reload();
      refreshCount();
    };
  }, [reload, refreshCount]);
  const groups = groupByDay(events, now);
  const quiet = !loading && !error && events.length === 0 && firing.length === 0;
  const channels = useAlertChannels(!connected);
  const noChannels = !channels.loading && !channels.error && channels.channels.length === 0;
  // Until the channels are read neither link shows, so one never swaps for the other.
  const settingsLink = !channels.loading && !noChannels;
  const channelPrompt = (
    <p className="text-sm text-muted-foreground">
      Alerts only show here.{" "}
      <Link to={settingsPath("notifications")} className="font-medium text-foreground underline-offset-4 hover:underline">
        Add a notification channel →
      </Link>
    </p>
  );

  // move archives (or, on Archived, restores) one item: its button waits
  // for the answer, then the item leaves the list and the list is read
  // again. A failure leaves it where it is.
  const move = async (ev: AlertEvent) => {
    setPending((p) => new Set(p).add(ev.id));
    try {
      await alertsPost(archived ? "restore-events" : "archive-events", { ids: [ev.id] });
      remove([ev.id]);
    } catch (e) {
      toast.error(archived ? "Could not restore the item" : "Could not archive the item", {
        description: e instanceof Error ? e.message : undefined,
      });
    } finally {
      setPending((p) => {
        const next = new Set(p);
        next.delete(ev.id);
        return next;
      });
      reloadNow.current();
    }
  };
  // archiveAll archives what the filters show, up to the newest item
  // listed, so one that arrived since is not archived unseen. A failure
  // keeps the confirmation open for another try.
  const archiveAll = async () => {
    const newest = confirmAll;
    if (!newest) return;
    try {
      await alertsPost("archive-events", {
        all: true,
        up_to: newest.created_at,
        up_to_id: newest.id,
        ...(serverId ? { server_id: serverId } : {}),
        ...(show !== "all" ? { kind: show } : {}),
      });
      remove(events.filter((e) => upToCutoff(e, newest)).map((e) => e.id));
    } catch (e) {
      toast.error("Could not archive the items", { description: e instanceof Error ? e.message : undefined });
      throw e;
    } finally {
      reloadNow.current();
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title="Inbox"
        subtitle={`Alerts and settings problems ${connected ? "of this server" : "from every server"}. Archive an item once it is handled.`}
        actions={
          <>
            {settingsLink ? (
              <Button asChild variant="ghost" size="sm" className="max-sm:h-10">
                <Link to={settingsPath("notifications")}>
                  Notification settings
                  <ArrowRight className="size-4" aria-hidden />
                </Link>
              </Button>
            ) : null}
          </>
        }
      />

      {connected ? <p className="text-sm text-muted-foreground">{CLOUD_NOTIFIES}</p> : null}
      {noChannels && (error || events.length > 0 || firing.length > 0) ? channelPrompt : null}

      <UnderlineTabs<Tab>
        value={tab}
        onValueChange={setTab}
        label="Inbox items shown"
        items={[
          { value: "active", label: "Active" },
          { value: "archived", label: "Archived" },
        ]}
      >
        <TabsContent value={tab} className="mt-6 space-y-6">
          <div className="flex flex-wrap items-center gap-2">
            <ToggleGroup
              type="single"
              size="sm"
              value={show}
              // Clicking the selected filter would unset it; the value stays.
              onValueChange={(v) => v && setShow(v as EventKindFilter)}
              aria-label="Show"
              className="gap-0 rounded-lg bg-muted p-[3px]"
            >
              {SHOW.map((o) => (
                <ToggleGroupItem key={o.value} value={o.value} className={FILTER_ITEM}>
                  {o.label}
                </ToggleGroupItem>
              ))}
            </ToggleGroup>
            {serverFilter ? (
              <Select value={serverId ?? ALL_SERVERS} onValueChange={setPicked}>
                <SelectTrigger className="h-10 w-44 sm:h-9" aria-label="Server">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={ALL_SERVERS}>All servers</SelectItem>
                  {servers.map((s) => (
                    <SelectItem key={s.id} value={s.id}>
                      {s.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            ) : null}
            {!archived && events.length > 0 ? (
              <Button variant="outline" size="sm" className="max-sm:h-10 sm:ml-auto" onClick={() => setConfirmAll(newestOf(events))}>
                <Archive className="size-4" aria-hidden />
                Archive all
              </Button>
            ) : null}
          </div>

          {error ? <p className="text-sm text-destructive">{error}</p> : null}

          {firing.length > 0 ? (
            <Section title="Firing now">
              <RowList label="Firing now">
                {firing.map((a) => (
                  <FiringRow key={activeKey(a)} alert={a} now={now} />
                ))}
              </RowList>
            </Section>
          ) : null}

          {quiet ? (
            <EmptyState
              icon={archived ? Archive : InboxIcon}
              title={EMPTY[tab][show]}
              action={noChannels && !archived ? channelPrompt : undefined}
            />
          ) : null}

          {groups.map((g) => (
            <Section key={g.key} title={g.label}>
              <RowList label={g.label}>
                {g.items.map((ev) => (
                  <EventRow
                    key={ev.id}
                    event={ev}
                    action={
                      <Button
                        variant="ghost"
                        size="icon"
                        className="size-10 sm:size-8"
                        disabled={pending.has(ev.id)}
                        onClick={() => void move(ev)}
                        aria-label={archived ? "Restore" : "Archive"}
                        title={archived ? "Restore" : "Archive"}
                      >
                        {archived ? <ArchiveRestore className="size-4" aria-hidden /> : <Archive className="size-4" aria-hidden />}
                      </Button>
                    }
                  />
                ))}
              </RowList>
            </Section>
          ))}

          {hasMore ? (
            <Button variant="outline" size="sm" className="max-sm:h-10" onClick={loadMore} disabled={loading}>
              Load more
            </Button>
          ) : null}
        </TabsContent>
      </UnderlineTabs>

      <ConfirmDialog
        open={confirmAll !== null}
        onOpenChange={(open) => {
          if (!open) setConfirmAll(null);
        }}
        title="Archive every item?"
        description={`${ARCHIVE_ALL[show]}${serverId ? " from this server" : ""} moves to Archived${connected ? "" : ", for everyone in your organization"}. You can restore an item from there; firing alerts keep firing.${connected ? " The Inbox in Winterflow cloud stays as it is." : ""}`}
        confirmLabel="Archive all"
        pendingLabel="Archiving…"
        destructive={false}
        onConfirm={archiveAll}
      />
    </div>
  );
}
