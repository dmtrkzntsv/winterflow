import type { NowItem } from "@/lib/kpi";
import { TONE_DOT_CLASS } from "@/lib/status";
import { cn } from "@/lib/utils";

// NowList is a server's live figures on one line (wrapping on a narrow
// screen): each a muted label, the value, and a muted note after it.
export function NowList({ items, className }: { items: NowItem[]; className?: string }) {
  return (
    <dl data-testid="now-list" className={cn("flex flex-wrap items-baseline gap-x-6 gap-y-2 text-sm", className)}>
      {items.map((it) => (
        <div key={it.label} className="flex min-w-0 items-baseline gap-1.5">
          <dt className="flex items-center gap-1.5 self-center text-xs text-muted-foreground">
            {it.tone ? (
              <span aria-hidden className={cn("size-1.5 rounded-full", TONE_DOT_CLASS[it.tone])} />
            ) : null}
            {it.label}
            {it.tone ? <span className="sr-only">{it.tone === "bad" ? "(critical)" : "(high)"}</span> : null}
          </dt>
          {/* A long mount path breaks anywhere rather than overflow. */}
          <dd className="min-w-0 font-semibold tabular-nums [overflow-wrap:anywhere]">
            {it.value}
            {it.detail ? (
              <span className="ml-1.5 text-xs font-normal text-muted-foreground">{it.detail}</span>
            ) : null}
          </dd>
        </div>
      ))}
    </dl>
  );
}

// NowStrip is NowList in a card: Monitoring's line over its widgets.
export function NowStrip({ items }: { items: NowItem[] }) {
  return (
    <div data-testid="now-strip" className="rounded-xl border bg-card px-4 py-2.5">
      <NowList items={items} />
    </div>
  );
}
