import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { UnderlineTabs } from "@/components/underline-tabs";
import { TabsContent } from "@/components/ui/tabs";

const ITEMS = [
  { value: "overview", label: "Overview" },
  { value: "logs", label: "Logs" },
] as const;

function renderTabs(value: "overview" | "logs", onValueChange = vi.fn()) {
  return render(
    <UnderlineTabs value={value} onValueChange={onValueChange} items={[...ITEMS]} label="App sections">
      <TabsContent value="overview">overview panel</TabsContent>
      <TabsContent value="logs">logs panel</TabsContent>
    </UnderlineTabs>,
  );
}

describe("UnderlineTabs", () => {
  it("fades the edge where tabs are scrolled out of view", () => {
    renderTabs("overview");
    const strip = screen.getByTestId("tab-strip");
    expect(strip.className).not.toContain("mask-image");
    // A strip wider than its box: more tabs to the right, then both sides.
    Object.defineProperty(strip, "clientWidth", { configurable: true, value: 200 });
    Object.defineProperty(strip, "scrollWidth", { configurable: true, value: 400 });
    fireEvent.scroll(strip);
    expect(strip.className).toContain("to_right,black_calc(100%-2rem),transparent");
    strip.scrollLeft = 100;
    fireEvent.scroll(strip);
    expect(strip.className).toContain("transparent,black_2rem");
    strip.scrollLeft = 200;
    fireEvent.scroll(strip);
    expect(strip.className).toContain("to_left");
  });

  it("shows the selected tab's panel under an underline tab bar", () => {
    renderTabs("logs");
    expect(screen.getByRole("tablist", { name: "App sections" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Logs" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "Logs" })).toHaveClass("border-b-2", "min-h-10");
    expect(screen.getByText("logs panel")).toBeInTheDocument();
    expect(screen.queryByText("overview panel")).not.toBeInTheDocument();
  });

  it("reports the tab picked", async () => {
    const onValueChange = vi.fn();
    renderTabs("logs", onValueChange);
    await userEvent.setup().click(screen.getByRole("tab", { name: "Overview" }));
    expect(onValueChange).toHaveBeenCalledWith("overview");
  });

  it("measures again when the tabs change, and when they resize", async () => {
    let resized: () => void = () => {};
    const observed: Element[] = [];
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(fn: () => void) {
          resized = fn;
        }
        observe(el: Element) {
          observed.push(el);
        }
        disconnect() {}
      },
    );
    try {
      const view = renderTabs("overview");
      const strip = screen.getByTestId("tab-strip");
      expect(observed).toEqual([strip, screen.getByRole("tablist")]);
      Object.defineProperty(strip, "clientWidth", { configurable: true, value: 200 });
      Object.defineProperty(strip, "scrollWidth", { configurable: true, value: 400 });
      // A tab added (say, Backups once the app has some) cuts the strip off.
      view.rerender(
        <UnderlineTabs value="overview" onValueChange={vi.fn()} items={[...ITEMS, { value: "backups", label: "Backups" }]}>
          <TabsContent value="overview">overview panel</TabsContent>
        </UnderlineTabs>,
      );
      await waitFor(() => expect(strip.className).toContain("to_right,black_calc(100%-2rem),transparent"));
      Object.defineProperty(strip, "scrollWidth", { configurable: true, value: 200 });
      act(() => resized());
      expect(strip.className).not.toContain("mask-image");
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("scrolls inside itself on a phone instead of widening the page", () => {
    renderTabs("logs");
    const list = screen.getByRole("tablist");
    expect(list).toHaveClass("w-max");
    expect(list.parentElement).toHaveClass("max-w-full", "overflow-x-auto");
  });

  it("brings the selected tab into view by scrolling the tab strip alone, never the page", () => {
    const scrollIntoView = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoView;
    const rect = (left: number, right: number) => ({ left, right, top: 0, bottom: 0, width: right - left, height: 0, x: left, y: 0, toJSON: () => ({}) });
    const spy = vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
      if (this.getAttribute("role") === "tab") return this.textContent === "Logs" ? rect(300, 380) : rect(0, 80);
      return this.classList.contains("overflow-x-auto") ? rect(0, 200) : rect(0, 0);
    });
    renderTabs("logs");
    const strip = screen.getByRole("tablist").parentElement!;
    expect(strip.scrollLeft).toBe(180);
    expect(scrollIntoView).not.toHaveBeenCalled();
    spy.mockRestore();
    // @ts-expect-error restoring jsdom's lack of scrollIntoView
    delete Element.prototype.scrollIntoView;
  });

  it("folds items marked more into a More menu on a phone, named after the open one", async () => {
    const onValueChange = vi.fn();
    const items = [
      { value: "overview", label: "Overview" },
      { value: "metrics", label: "Metrics", more: true },
      { value: "settings", label: "Settings", more: true, name: "App settings" },
    ];
    const { rerender } = render(
      <UnderlineTabs value="overview" onValueChange={onValueChange} items={items}>
        <TabsContent value="overview">overview panel</TabsContent>
      </UnderlineTabs>,
    );
    // From sm up the folded items are plain tabs; below sm they hide.
    expect(screen.getByRole("tab", { name: "Metrics" })).toHaveClass("max-sm:hidden");
    expect(screen.getByRole("tab", { name: "Overview" })).not.toHaveClass("max-sm:hidden");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "More" }));
    await user.click(await screen.findByRole("menuitemradio", { name: "App settings" }));
    expect(onValueChange).toHaveBeenCalledWith("settings");
    rerender(
      <UnderlineTabs value="settings" onValueChange={onValueChange} items={items}>
        <TabsContent value="settings">settings panel</TabsContent>
      </UnderlineTabs>,
    );
    expect(screen.getByRole("button", { name: /App settings/ })).toHaveAttribute("data-state", "active");
    // The menu sits beside the scrolling strip, never inside it.
    expect(screen.getByTestId("tab-strip")).not.toContainElement(screen.getByRole("button", { name: /App settings/ }));
    // On a desktop the folded items are plain tabs: arrows switch at once.
    expect(screen.getByRole("tab", { name: "Overview" })).toHaveAttribute("tabindex", "-1");
  });

  it("on a phone, enters the strip on a shown tab while one is folded, and arrows only move focus", async () => {
    const matchMedia = vi.fn((query: string) => ({
      matches: true,
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }));
    vi.stubGlobal("matchMedia", matchMedia);
    try {
      const onValueChange = vi.fn();
      const items = [
        { value: "overview", label: "Overview" },
        { value: "logs", label: "Logs" },
        { value: "settings", label: "Settings", more: true },
      ];
      render(
        <UnderlineTabs value="settings" onValueChange={onValueChange} items={items}>
          <TabsContent value="settings">settings panel</TabsContent>
        </UnderlineTabs>,
      );
      const overview = screen.getByRole("tab", { name: "Overview" });
      const user = userEvent.setup();
      await user.tab();
      expect(overview).toHaveFocus();
      await user.keyboard("{ArrowRight}");
      expect(screen.getByRole("tab", { name: "Logs" })).toHaveFocus();
      expect(onValueChange).not.toHaveBeenCalled();
      expect(screen.getByText("settings panel")).toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
