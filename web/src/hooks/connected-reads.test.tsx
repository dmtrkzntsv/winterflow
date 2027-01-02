import type { ReactNode } from "react";
import { act, render, renderHook, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { FiringBanner } from "@/components/alerts/firing-banner";
import { TargetAlertsCard } from "@/components/alerts/target-alerts-card";
import { NotificationsContext } from "@/context/notifications-context-base";
import { useActiveAlerts } from "@/hooks/use-alerts";
import { useAppInstance } from "@/hooks/use-app-instance";
import { useCloudflareAccount } from "@/hooks/use-cloudflare-account";
import { useTemplateCount } from "@/hooks/use-template-count";
import { usePublications } from "@/lib/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { connectInstance } from "@/test/instance";
import { quietNotifications } from "@/test/notifications";

const wrapper = ({ children }: { children: ReactNode }) => (
  <MemoryRouter>
    <NotificationsContext.Provider value={quietNotifications}>{children}</NotificationsContext.Provider>
  </MemoryRouter>
);

// What a connected server doesn't have is not asked for: each read would
// answer 404, and some again every minute.
describe("reads of what only the cloud has", () => {
  let api: ReturnType<typeof fakeAPI>;
  beforeEach(() => {
    connectInstance();
    api = fakeAPI({});
  });
  afterEach(async () => {
    await act(async () => {});
    expect(api.calls).toEqual([]);
    vi.unstubAllGlobals();
  });

  it("alerts", () => {
    expect(renderHook(() => useActiveAlerts("s1"), { wrapper }).result.current).toMatchObject({ data: [], loading: false, error: null });
  });

  it("the alert parts of a page", () => {
    const { container } = render(
      <>
        <FiringBanner serverId="s1" />
        <TargetAlertsCard serverId="s1" targetLabel="homelab" defaultOpen />
      </>,
      { wrapper },
    );
    // Only the banner's empty status line.
    expect(container).toHaveTextContent(/^$/);
    expect(screen.queryByText("Manage rules")).not.toBeInTheDocument();
  });

  it("the Cloudflare account and addresses", () => {
    expect(renderHook(() => useCloudflareAccount(), { wrapper }).result.current).toMatchObject({ connection: null, error: "" });
    expect(renderHook(() => usePublications("s1"), { wrapper }).result.current).toMatchObject({ answer: null, error: "", off: true });
  });

  it("templates: none to start from, and no wait for an app's", () => {
    expect(renderHook(() => useTemplateCount(), { wrapper }).result.current).toBe(0);
    const app = { id: "a1", serverId: "s1", templateId: "t1" };
    expect(renderHook(() => useAppInstance(app), { wrapper }).result.current).toMatchObject({ loading: false, error: "", instance: null });
  });
});
