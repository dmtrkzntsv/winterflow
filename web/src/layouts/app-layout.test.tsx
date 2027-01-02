import type { ReactNode } from "react";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { useSidebar } from "@/components/ui/use-sidebar";
import { useCommandPalette } from "@/context/use-palette";
import { AppLayout } from "@/layouts/app-layout";
import { useHeadingInView, usePageTitle } from "@/layouts/use-page-title";
import { readCloudState, type CloudState } from "@/lib/cloud-state";
import { fakeAPI } from "@/test/fake-api";
import { connectInstance } from "@/test/instance";
import { stubViewport } from "@/test/media";

let mustChange = false;
vi.mock("@/context/use-profile", () => ({
  useProfile: () => ({
    profile: { user_id: "u1", name: "Ann", email: "ann@example.test", must_change_password: mustChange },
  }),
}));
const auth = vi.hoisted(() => ({
  keysLeft: null as number | null,
  dismissKeysLeft: vi.fn(),
  recheck: vi.fn(async () => {}),
}));
vi.mock("@/context/use-auth", () => ({ useAuth: () => auth }));
const stream = vi.hoisted(() => ({ connected: false, subscribe: () => () => {}, waitFor: vi.fn() }));
vi.mock("@/context/use-notifications", () => ({ useNotifications: () => stream }));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ servers: [], activeServerId: "s1", refresh: vi.fn(), selectServer: vi.fn() }),
}));
// The sidebar has its own tests; this stand-in shows whether the phone
// sheet is open.
vi.mock("@/components/app-sidebar", () => ({
  AppSidebar: function SidebarStub() {
    return <p>{useSidebar().openMobile ? "menu open" : "menu closed"}</p>;
  },
}));
vi.mock("@/components/command-palette", () => ({ CommandPalette: () => null }));
// The New app chooser has its own tests (with the sidebar).
vi.mock("@/components/new-app/new-app-dialog-provider", () => ({
  NewAppDialogProvider: ({ children }: { children: ReactNode }) => children,
}));
vi.mock("@/components/alerts/alert-toasts", () => ({ AlertToasts: () => null }));
vi.mock("@/components/new-app/create-outcomes", () => ({ CreateOutcomes: () => null }));
vi.mock("@/components/server-creation-dialog", () => ({ ServerSelectionDialog: () => null }));

function Page({ title }: { title: string }) {
  usePageTitle(title);
  const { open } = useCommandPalette();
  return (
    <p>
      {title} body{open ? " (palette open)" : ""}
    </p>
  );
}

// TitledPage has its own H1, like PageHeader and AppHeader.
function TitledPage({ title }: { title: string }) {
  usePageTitle(title);
  const h1 = useHeadingInView<HTMLHeadingElement>();
  return <h1 ref={h1}>{title}</h1>;
}

function renderAt(url: string) {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <Routes>
        <Route element={<AppLayout />}>
          <Route path="/server/s1/monitoring" element={<Page title="Monitoring" />} />
          <Route path="/settings/members" element={<Page title="Members" />} />
          <Route path="/server/s1/apps" element={<TitledPage title="Apps" />} />
          <Route path="/settings/password" element={<Page title="Password" />} />
        </Route>
      </Routes>
    </MemoryRouter>,
  );
}

describe("AppLayout", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    mustChange = false;
    document.title = "";
  });

  it("has no breadcrumb or top bar on a desktop, and names the browser tab after the page", async () => {
    renderAt("/settings/members");
    expect(screen.getByText("Members body")).toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: /breadcrumb/i })).not.toBeInTheDocument();
    expect(screen.queryByTestId("mobile-top-bar")).not.toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("Members · Winterflow"));
  });

  it("shows a slim top bar on a phone: menu, the page's title, search", async () => {
    stubViewport(375);
    const user = userEvent.setup();
    renderAt("/server/s1/monitoring");
    const bar = screen.getByTestId("mobile-top-bar");
    expect(await within(bar).findByText("Monitoring")).toBeInTheDocument();

    const menu = within(bar).getByRole("button", { name: "Open menu" });
    expect(menu).toHaveAttribute("aria-expanded", "false");
    await user.click(menu);
    expect(screen.getByText("menu open")).toBeInTheDocument();
    expect(menu).toHaveAttribute("aria-expanded", "true");

    await user.click(within(bar).getByRole("button", { name: "Search" }));
    expect(screen.getByText(/palette open/)).toBeInTheDocument();
  });

  it("leaves the phone top bar's title empty while the page's own H1 is in view, and shows it once it scrolls out", async () => {
    stubViewport(375);
    let report: (inView: boolean) => void = () => {};
    let rootMargin = "";
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        constructor(cb: IntersectionObserverCallback, opts?: IntersectionObserverInit) {
          rootMargin = opts?.rootMargin ?? "";
          report = (isIntersecting) => cb([{ isIntersecting } as IntersectionObserverEntry], this as unknown as IntersectionObserver);
        }
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    renderAt("/server/s1/apps");
    const bar = screen.getByTestId("mobile-top-bar");
    // The bar sticks over the page: the H1 behind it is not in view.
    expect(rootMargin).toBe("-56px 0px 0px 0px");
    // Not reported yet: the title shows.
    expect(await within(bar).findByText("Apps")).toBeInTheDocument();
    act(() => report(true));
    await waitFor(() => expect(within(bar).queryByText("Apps")).not.toBeInTheDocument());
    // The browser tab keeps the title.
    expect(document.title).toBe("Apps · Winterflow");
    act(() => report(false));
    expect(await within(bar).findByText("Apps")).toBeInTheDocument();
  });

  it("never shows the title in the phone top bar for a frame when the page opens with its H1 in view", () => {
    stubViewport(375);
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    // The H1 sits below the bar, on screen.
    const rect = vi
      .spyOn(Element.prototype, "getBoundingClientRect")
      .mockReturnValue({ top: 80, bottom: 112, height: 32, left: 0, right: 300, width: 300, x: 0, y: 80, toJSON: () => ({}) });
    try {
      renderAt("/server/s1/apps");
      // Measured before the first paint, no observer answer needed.
      expect(within(screen.getByTestId("mobile-top-bar")).queryByText("Apps")).not.toBeInTheDocument();
    } finally {
      rect.mockRestore();
    }
  });

  it("offers a Skip to content link first, which moves focus to the page", async () => {
    const user = userEvent.setup();
    renderAt("/settings/members");
    await user.tab();
    const skip = screen.getByRole("link", { name: "Skip to content" });
    expect(skip).toHaveFocus();
    await user.click(skip);
    expect(screen.getByTestId("page")).toHaveFocus();
  });

  it("caps reading pages at 1100px and gives Monitoring the full width", () => {
    const { unmount } = renderAt("/settings/members");
    expect(screen.getByTestId("page")).toHaveClass("max-w-[1100px]");
    unmount();
    renderAt("/server/s1/monitoring");
    expect(screen.getByTestId("page")).not.toHaveClass("max-w-[1100px]");
  });

  it("sends a user on a temporary password to Settings → Password", () => {
    mustChange = true;
    renderAt("/settings/members");
    expect(screen.getByText("Password body")).toBeInTheDocument();
  });

  describe("on a connected server", () => {
    const cloudSays = async (over: Partial<CloudState>) => {
      fakeAPI({ "/api/v1/console/get-cloud-state": { state: "connected", since: "2027-01-01T00:00:00Z", reason: "", ...over } });
      await act(() => readCloudState().then(() => {}));
    };
    const bar = () => screen.queryByTestId("cloud-state");
    afterEach(() => {
      auth.keysLeft = null;
      auth.dismissKeysLeft.mockClear();
      auth.recheck.mockClear();
      vi.useRealTimers();
    });

    it("says that there is no connection to the cloud, and nothing while there is one", async () => {
      connectInstance();
      await cloudSays({});
      renderAt("/server/s1/apps");
      expect(bar()).not.toBeInTheDocument();
      await cloudSays({ state: "connecting" });
      expect(bar()).toHaveTextContent("Not connected to Winterflow cloud.");
    });

    it.each(["refused", "off"] as const)("shows the server's reason as it is when the state is %s", async (state) => {
      connectInstance();
      renderAt("/server/s1/apps");
      await cloudSays({ state, reason: "The cloud no longer knows this server." });
      expect(bar()).toHaveTextContent("The cloud no longer knows this server.");
    });

    it("asks for the state again every 30 seconds while the page is visible", async () => {
      vi.useFakeTimers();
      connectInstance();
      await cloudSays({});
      renderAt("/server/s1/apps");
      await act(() => vi.advanceTimersByTimeAsync(61_000));
      expect(auth.recheck).toHaveBeenCalledTimes(2);
      vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
      await act(() => vi.advanceTimersByTimeAsync(61_000));
      expect(auth.recheck).toHaveBeenCalledTimes(2);
      vi.restoreAllMocks();
    });

    it("asks nothing and shows nothing elsewhere", async () => {
      vi.useFakeTimers();
      renderAt("/server/s1/apps");
      await act(() => vi.advanceTimersByTimeAsync(61_000));
      expect(auth.recheck).not.toHaveBeenCalled();
      expect(bar()).not.toBeInTheDocument();
    });

    it.each([
      [3, "3 recovery keys left.", "Make another"],
      [1, "1 recovery key left.", "Make another"],
      [0, "No recovery keys left. Make one before you sign out.", "Make a key"],
    ])("says after the sign-in that %i are left and offers another", async (left, text, link) => {
      connectInstance();
      auth.keysLeft = left;
      renderAt("/server/s1/apps");
      const line = screen.getByTestId("keys-left");
      expect(line).toHaveTextContent(text);
      expect(within(line).getByRole("link", { name: link })).toHaveAttribute("href", "/server/s1/settings/recovery-keys");
      await userEvent.setup().click(within(line).getByRole("button", { name: "Dismiss" }));
      expect(auth.dismissKeysLeft).toHaveBeenCalled();
    });
  });
});
