import type { ReactNode } from "react";
import { act, renderHook } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { NotificationsContext } from "@/context/notifications-context-base";
import { useAlertChannels } from "@/hooks/use-alert-channels";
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

  it("notification channels", () => {
    expect(renderHook(() => useAlertChannels(false), { wrapper }).result.current).toMatchObject({ channels: [], error: null });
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
