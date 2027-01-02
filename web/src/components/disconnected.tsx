import type { ReactNode } from "react";

import { PageHeader } from "@/components/page-header";
import { useServers } from "@/context/use-servers";
import { relativeTime } from "@/lib/utils";

// DisconnectedNotice is the line over what is left of a server that was
// disconnected from Winterflow on its own machine: its history stays, and
// nothing here can reach it any more.
export function DisconnectedNotice({ at }: { at: string }) {
  return (
    <p className="rounded-xl border bg-card px-4 py-2.5 text-sm text-muted-foreground">
      This server was disconnected {relativeTime(new Date(at))}. Winterflow keeps its history and no longer manages it.
    </p>
  );
}

// WhileInCloud is a page that needs the active server's agent: on a
// disconnected server its address says so instead.
export function WhileInCloud({ title, children }: { title: string; children: ReactNode }) {
  const at = useServers().activeServer?.disconnectedAt;
  if (!at) return children;
  return (
    <div className="space-y-6">
      <PageHeader title={title} />
      <DisconnectedNotice at={at} />
    </div>
  );
}
