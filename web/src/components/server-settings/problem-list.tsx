import type { ReactNode } from "react";
import { CircleX, Info, TriangleAlert } from "lucide-react";

import { MAX_SHOWN_PROBLEMS, sectionProblems, type Problem } from "@/lib/server-settings";
import { cn } from "@/lib/utils";

const LOOK: Record<Problem["severity"], { icon: typeof Info; tone: string; label: string }> = {
  error: { icon: CircleX, tone: "border-status-bad/40 bg-status-bad/5 [&>svg]:text-status-bad", label: "Error" },
  warning: { icon: TriangleAlert, tone: "border-status-warn/40 bg-status-warn/5 [&>svg]:text-status-warn", label: "Warning" },
  info: { icon: Info, tone: "border-border bg-muted/30 [&>svg]:text-muted-foreground", label: "Note" },
};

// ProblemList shows the problems of one settings section, errors before
// warnings, the first MAX_SHOWN_PROBLEMS and how many more. action adds a
// control under a problem ("Try again").
export function ProblemList({
  problems,
  section,
  action,
  className,
}: {
  problems: Problem[];
  section: string;
  action?: (p: Problem) => ReactNode;
  className?: string;
}) {
  const all = sectionProblems(problems, section);
  if (all.length === 0) return null;
  const shown = all.slice(0, MAX_SHOWN_PROBLEMS);
  const more = all.length - shown.length;
  return (
    <ul aria-label="Problems" className={cn("space-y-2", className)}>
      {shown.map((p) => {
        const look = LOOK[p.severity] ?? LOOK.info;
        const Icon = look.icon;
        const extra = action?.(p);
        return (
          <li
            key={p.id}
            data-severity={p.severity}
            className={cn("flex items-start gap-2 rounded-xl border px-4 py-2.5 text-sm text-foreground", look.tone)}
          >
            <Icon className="mt-0.5 size-4 shrink-0" aria-label={look.label} />
            <div className="min-w-0 flex-1 space-y-2">
              <p className="break-words [overflow-wrap:anywhere]">{p.message}</p>
              {extra ? <div>{extra}</div> : null}
            </div>
          </li>
        );
      })}
      {more > 0 ? <li className="px-1 text-xs text-muted-foreground">{`${more} more`}</li> : null}
    </ul>
  );
}
