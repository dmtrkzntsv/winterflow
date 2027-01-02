import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { SlidersHorizontal } from "lucide-react";

import { OverrideDialog } from "@/components/alerts/override-dialog";
import { Disclosure } from "@/components/disclosure";
import { StatusPill } from "@/components/status";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { alertsGet, useActiveAlerts } from "@/hooks/use-alerts";
import {
  conditionText,
  effective,
  formatThreshold,
  hasThreshold,
  metricInfo,
  type Channel,
  type Override,
  type Rule,
  type TargetKind,
} from "@/lib/alerts";
import { useCloudState } from "@/lib/cloud-state";
import { CLOUD_NOTIFIES, CLOUD_WATCHES, RULES_IN_CLOUD, RULES_NOT_SENT, useInstance } from "@/lib/instance";
import { settingsPath } from "@/lib/routes";
import type { StatusInfo } from "@/lib/status";
import { cn } from "@/lib/utils";

type Props = {
  serverId: string;
  // appId targets one app; empty or absent targets the server itself.
  appId?: string;
  // targetLabel names the target in dialogs ("prod-1", "nextcloud").
  targetLabel: string;
  // defaultOpen starts the section expanded (collapsed by default).
  defaultOpen?: boolean;
};

const FIRING: StatusInfo = { tone: "bad", label: "Firing" };

// ruleName tells a rule from the others of its kind by its own setting:
// "Server down", "CPU above 90%".
function ruleName(r: Rule): string {
  const info = metricInfo(r.target_kind, r.metric);
  if (!hasThreshold(r.metric)) return `${r.target_kind === "app" ? "App" : "Server"} down`;
  return `${info?.label ?? r.metric} above ${info ? formatThreshold(info.unit, r.threshold) : r.threshold}`;
}

// TargetAlertsCard is "Alert rules for this server/app", collapsed under a
// server's Monitoring charts and an app's Metrics tab (spec §5). Opened, it
// lists every org rule of the target's kind with its effective setting here,
// adjustable per target (overrides). The rules are read only once it is
// opened: a collapsed section costs nothing. On a connected server they are the
// cloud's, and only shown.
export function TargetAlertsCard({ serverId, appId = "", targetLabel, defaultOpen = false }: Props) {
  const { connected } = useInstance();
  const kind: TargetKind = appId ? "app" : "server";
  return (
    <section aria-label="Alert rules" className="relative">
      {connected ? null : (
        <Link
          to={settingsPath("notifications")}
          className="absolute top-0 right-0 inline-flex min-h-10 items-center text-xs text-muted-foreground transition-colors duration-150 hover:text-foreground hover:underline"
        >
          Manage rules
        </Link>
      )}
      <Disclosure label={`Alert rules for this ${kind}`} defaultOpen={defaultOpen}>
        <TargetRules serverId={serverId} appId={appId} kind={kind} targetLabel={targetLabel} readOnly={connected} />
      </Disclosure>
    </section>
  );
}

// TargetRules is the opened section's body; it mounts (and fetches) only
// while the Disclosure is open.
function TargetRules({
  serverId,
  appId,
  kind,
  targetLabel,
  readOnly,
}: {
  serverId: string;
  appId: string;
  kind: TargetKind;
  targetLabel: string;
  readOnly: boolean;
}) {
  const { data: active, updatedAt } = useActiveAlerts(serverId, appId || null);
  // Nothing here changes a cloud's rules, and nothing says that they changed:
  // they are read again with the firing alerts, each minute while it is open.
  const cloudRead = readOnly ? updatedAt : null;
  const notSent = useCloudState()?.alert_rules_sent === false && readOnly;
  const firing = new Set(active.filter((a) => a.app_id === appId).map((a) => a.rule_id));
  const [rules, setRules] = useState<Rule[]>([]);
  const [overrides, setOverrides] = useState<Override[]>([]);
  const [channels, setChannels] = useState<Channel[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [adjusting, setAdjusting] = useState<Rule | null>(null);
  // version bumps after an override changes, reloading the rules.
  const [version, setVersion] = useState(0);

  useEffect(() => {
    let current = true;
    const target: Record<string, string> = { server_id: serverId };
    if (appId) target.app_id = appId;
    Promise.all([
      alertsGet<Rule[] | null>("get-rules"),
      alertsGet<Override[] | null>("get-overrides", target),
      readOnly ? null : alertsGet<Channel[] | null>("get-channels"),
    ])
      .then(([r, o, c]) => {
        if (!current) return;
        setRules((r ?? []).filter((x) => x.target_kind === kind));
        setOverrides(o ?? []);
        setChannels(c ?? []);
        setError(null);
        setLoaded(true);
      })
      .catch((e: unknown) => {
        if (current) setError(e instanceof Error ? e.message : "Failed to load alert rules");
      });
    return () => {
      current = false;
    };
  }, [serverId, appId, kind, readOnly, cloudRead, version]);

  return (
    <div className="space-y-2">
      {readOnly ? (
        <div className="space-y-1 text-sm text-muted-foreground">
          <p>{RULES_IN_CLOUD}</p>
          <p>{CLOUD_NOTIFIES}</p>
        </div>
      ) : null}
      {error ? <p className="text-sm text-destructive">{error}</p> : null}
      <ul className="grid gap-1.5" aria-label="Rules">
        {rules.map((r) => {
          const o = overrides.find((x) => x.rule_id === r.id);
          const eff = effective(r, o);
          const info = metricInfo(r.target_kind, r.metric);
          return (
            <li key={r.id} className="flex min-h-10 items-center gap-2 text-sm" data-testid="target-rule">
              <span className={cn("min-w-0 flex-1 truncate", !eff.enabled && "text-muted-foreground line-through")}>
                {hasThreshold(r.metric) ? (
                  <>
                    <span className="font-medium">{info?.label ?? r.metric}</span>{" "}
                    {conditionText(r.metric, info?.unit ?? "", eff.threshold, eff.duration_minutes)}
                  </>
                ) : (
                  <span className="font-medium">Down for {eff.duration_minutes} min</span>
                )}
                {readOnly && kind === "server" && !hasThreshold(r.metric) && eff.enabled ? (
                  <span className="block text-xs whitespace-normal text-muted-foreground">{CLOUD_WATCHES}</span>
                ) : null}
              </span>
              {firing.has(r.id) ? <StatusPill status={FIRING} /> : null}
              {o ? <Badge variant="secondary">{o.disabled ? "Off here" : "Adjusted"}</Badge> : null}
              {readOnly ? null : (
                <Button
                  variant="ghost"
                  size="icon"
                  className="size-8 max-sm:size-10"
                  aria-label={`Adjust the “${ruleName(r)}” rule for ${targetLabel}`}
                  onClick={() => setAdjusting(r)}
                >
                  <SlidersHorizontal className="size-3.5" />
                </Button>
              )}
            </li>
          );
        })}
        {loaded && rules.length === 0 ? (
          <li className="text-sm text-muted-foreground">{notSent ? RULES_NOT_SENT : `No ${kind} rules yet.`}</li>
        ) : null}
      </ul>

      {adjusting ? (
        <OverrideDialog
          key={adjusting.id}
          open
          onOpenChange={(open) => !open && setAdjusting(null)}
          rule={adjusting}
          override={overrides.find((x) => x.rule_id === adjusting.id)}
          channels={channels}
          serverId={serverId}
          appId={appId}
          targetLabel={targetLabel}
          onSaved={() => setVersion((v) => v + 1)}
        />
      ) : null}
    </div>
  );
}
