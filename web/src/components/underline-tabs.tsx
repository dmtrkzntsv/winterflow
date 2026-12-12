import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";

import { ChevronDown } from "lucide-react";

import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { cn } from "@/lib/utils";

// FADE masks the edge of the strip where more tabs hide, so a cut-off
// strip says it scrolls.
const FADE = {
  right: "[mask-image:linear-gradient(to_right,black_calc(100%-2rem),transparent)]",
  left: "[mask-image:linear-gradient(to_left,black_calc(100%-2rem),transparent)]",
  both: "[mask-image:linear-gradient(to_right,transparent,black_2rem,black_calc(100%-2rem),transparent)]",
} as const;

const triggerClass =
  "-mb-px min-h-10 rounded-none border-b-2 border-transparent px-0.5 pb-2.5 pt-1 text-muted-foreground shadow-none transition-colors duration-150 hover:text-foreground sm:px-1 data-[state=active]:border-foreground data-[state=active]:bg-transparent data-[state=active]:text-foreground data-[state=active]:shadow-none";

export type UnderlineTabsProps<T extends string> = {
  value: T;
  onValueChange: (value: T) => void;
  // An item marked more sits in a "More" menu on a phone (below sm) and is
  // a tab from sm up; name is its plain-text name for that menu (label
  // when that is a string).
  // flag is a small mark (an icon with its own label) shown beside the More
  // button while a folded item has it, so the button's text stays short.
  items: { value: T; label: ReactNode; more?: boolean; name?: string; flag?: ReactNode }[];
  // children are the panels (TabsContent from components/ui/tabs).
  children: ReactNode;
  // label names the tab list for assistive tech.
  label?: string;
  className?: string;
};

// UnderlineTabs is the app's one tab style: an underline bar that scrolls
// inside itself on a phone (and brings the selected tab into view), over
// the caller's panels; items marked more fold into a "More" menu on a phone
// (it reads the picked item's name while that one is open). Pair it with useTabParam to keep the tab in ?tab=.
export function UnderlineTabs<T extends string>({
  value,
  onValueChange,
  items,
  children,
  label,
  className,
}: UnderlineTabsProps<T>) {
  const bar = useRef<HTMLDivElement | null>(null);
  // hidden says on which side tabs are scrolled out of view.
  const [hidden, setHidden] = useState<keyof typeof FADE | null>(null);
  const measure = useCallback(() => {
    const strip = bar.current;
    if (!strip) return;
    const left = strip.scrollLeft > 1;
    const right = strip.scrollLeft + strip.clientWidth < strip.scrollWidth - 1;
    setHidden(left && right ? "both" : left ? "left" : right ? "right" : null);
  }, []);
  // Measured once laid out and whenever the tabs change (one added or
  // gone), then on every scroll (a tab brought into view scrolls the strip
  // too) and resize, of the window or of the tabs (a label that grew).
  const tabs = items.map((item) => item.value).join("\n");
  useEffect(() => {
    const frame = requestAnimationFrame(measure);
    window.addEventListener("resize", measure);
    const strip = bar.current;
    const sizes = typeof ResizeObserver === "function" && strip ? new ResizeObserver(() => measure()) : null;
    if (strip && sizes) {
      sizes.observe(strip);
      if (strip.firstElementChild) sizes.observe(strip.firstElementChild);
    }
    return () => {
      cancelAnimationFrame(frame);
      window.removeEventListener("resize", measure);
      sizes?.disconnect();
    };
  }, [measure, tabs]);
  // Only the strip scrolls (scrollIntoView would scroll the page as well
  // when the tabs sit below the fold).
  useEffect(() => {
    const strip = bar.current;
    // The active tab, or the More button standing for it on a phone (a
    // folded tab is display:none there, so it has no box to scroll to).
    const active = strip?.querySelector<HTMLElement>('[role="tab"][data-state="active"]');
    const folded = active ? getComputedStyle(active).display === "none" : false;
    const tab = folded ? strip?.querySelector<HTMLElement>("[data-more-tabs]") : active;
    if (!strip || !tab) return;
    const within = strip.getBoundingClientRect();
    const at = tab.getBoundingClientRect();
    if (at.left < within.left) strip.scrollLeft -= within.left - at.left;
    else if (at.right > within.right) strip.scrollLeft += at.right - within.right;
  }, [value]);

  const more = items.filter((item) => item.more);
  const picked = more.find((item) => item.value === value);

  return (
    // While a folded tab is open its trigger is hidden on phones, so focus
    // entering the strip lands on another tab: with manual activation that
    // only moves focus, it doesn't switch the open tab.
    <Tabs
      value={value}
      onValueChange={(next) => onValueChange(next as T)}
      activationMode={picked ? "manual" : "automatic"}
      className={className}
    >
      <div
        ref={bar}
        data-testid="tab-strip"
        onScroll={measure}
        className={cn("-mx-1 max-w-full shrink-0 overflow-x-auto px-1", hidden && FADE[hidden])}
      >
        <TabsList
          aria-label={label}
          className="h-auto w-max min-w-full justify-start gap-6 rounded-none border-b bg-transparent p-0"
        >
          {items.map((item) => (
            <TabsTrigger
              key={item.value}
              value={item.value}
              className={cn(triggerClass, item.more && "max-sm:hidden")}
            >
              {item.label}
            </TabsTrigger>
          ))}
          {more.length > 0 ? (
            <DropdownMenu>
              <DropdownMenuTrigger
                data-more-tabs=""
                data-state={picked ? "active" : "inactive"}
                className={cn(triggerClass, "inline-flex items-center gap-1 text-sm font-medium sm:hidden")}
              >
                {picked ? nameOf(picked) : "More"}
                {more.map((item) => (item.flag ? <span key={item.value}>{item.flag}</span> : null))}
                <ChevronDown className="size-3.5" aria-hidden />
                {picked ? <span className="sr-only"> (more sections)</span> : null}
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuRadioGroup value={value} onValueChange={(next) => onValueChange(next as T)}>
                  {more.map((item) => (
                    <DropdownMenuRadioItem key={item.value} value={item.value} className="min-h-10">
                      {nameOf(item)}
                      {item.flag}
                    </DropdownMenuRadioItem>
                  ))}
                </DropdownMenuRadioGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          ) : null}
        </TabsList>
      </div>
      {children}
    </Tabs>
  );
}

function nameOf(item: { value: string; label: ReactNode; name?: string }): string {
  return item.name ?? (typeof item.label === "string" ? item.label : item.value);
}
