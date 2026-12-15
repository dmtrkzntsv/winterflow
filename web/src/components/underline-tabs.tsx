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
import { useIsPhone } from "@/hooks/use-is-phone";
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
  // disabled greys an item out that can't be used yet; hint says why (on
  // hover, to assistive tech, and under it in the More menu).
  items: { value: T; label: ReactNode; more?: boolean; name?: string; flag?: ReactNode; disabled?: boolean; hint?: string }[];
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
  const phone = useIsPhone();
  const more = items.filter((item) => item.more);
  const picked = more.find((item) => item.value === value);
  // folded: the open tab is in the More menu, its own trigger hidden.
  const folded = phone && !!picked;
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
  // when the tabs sit below the fold). A folded tab has no box in it: the
  // More button standing for it sits beside the strip, always in view.
  useEffect(() => {
    const strip = bar.current;
    const tab = strip?.querySelector<HTMLElement>('[role="tab"][data-state="active"]');
    if (!strip || !tab || getComputedStyle(tab).display === "none") return;
    const within = strip.getBoundingClientRect();
    const at = tab.getBoundingClientRect();
    if (at.left < within.left) strip.scrollLeft -= within.left - at.left;
    else if (at.right > within.right) strip.scrollLeft += at.right - within.right;
  }, [value]);
  return (
    // On a phone the menu's items are hidden triggers: disabled, Radix
    // skips them, so the Tab key enters the strip on a shown tab (not on a
    // hidden open one) and arrows move between shown tabs only.
    // Activation is manual then, so moving focus doesn't switch away from
    // the open tab. From sm up nothing is folded.
    <Tabs
      value={value}
      onValueChange={(next) => onValueChange(next as T)}
      activationMode={folded ? "manual" : "automatic"}
      className={className}
    >
      <div className="flex min-w-0 items-stretch">
        <div
          ref={bar}
          data-testid="tab-strip"
          onScroll={measure}
          className={cn("-mx-1 min-w-0 max-w-full flex-1 shrink-0 overflow-x-auto px-1", hidden && FADE[hidden])}
        >
          <TabsList
            aria-label={label}
            className="h-auto w-max min-w-full justify-start gap-6 rounded-none border-b bg-transparent p-0"
          >
            {items.map((item) => {
              const trigger = (
                <TabsTrigger
                  key={item.value}
                  value={item.value}
                  className={cn(triggerClass, item.more && "max-sm:hidden")}
                  disabled={(phone && item.more) || item.disabled}
                  aria-description={item.disabled ? item.hint : undefined}
                >
                  {item.label}
                </TabsTrigger>
              );
              // A disabled button gets no hover in every browser: the hint
              // sits on a wrapper.
              return item.disabled && item.hint ? (
                <span key={item.value} title={item.hint} className={cn("inline-flex", item.more && "max-sm:hidden")}>
                  {trigger}
                </span>
              ) : (
                trigger
              );
            })}
          </TabsList>
        </div>
        {more.length > 0 ? (
          // Beside the strip, not in it: on a narrow phone the menu is
          // never scrolled out of sight.
          <div className="flex shrink-0 items-stretch border-b pl-4 sm:hidden">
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
                    <DropdownMenuRadioItem key={item.value} value={item.value} className="min-h-10" disabled={item.disabled}>
                      {item.disabled && item.hint ? (
                        <span>
                          {nameOf(item)}
                          <span className="block text-xs text-muted-foreground">{item.hint}</span>
                        </span>
                      ) : (
                        nameOf(item)
                      )}
                      {item.flag}
                    </DropdownMenuRadioItem>
                  ))}
                </DropdownMenuRadioGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        ) : null}
      </div>
      {children}
    </Tabs>
  );
}

function nameOf(item: { value: string; label: ReactNode; name?: string }): string {
  return item.name ?? (typeof item.label === "string" ? item.label : item.value);
}
