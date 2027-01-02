import { renderHook, act } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { fetchAuthState } from "@/lib/auth-state";
import { useInstance } from "@/lib/instance";
import { CONNECTED_STATE } from "@/test/instance";
import { fakeAPI } from "@/test/fake-api";

const build = vi.hoisted(() => ({ standalone: true }));
vi.mock("@/config", async (orig) => ({
  ...(await orig<typeof import("@/config")>()),
  get isStandalone() {
    return build.standalone;
  },
}));

beforeEach(() => {
  build.standalone = true;
});

describe("useInstance", () => {
  it.each([
    [true, "standalone", true],
    [false, "distributed", false],
  ] as const)("is the build's own mode until the server answers (standalone build: %s)", (standalone, mode, oneServer) => {
    build.standalone = standalone;
    const { result } = renderHook(() => useInstance());
    expect(result.current).toMatchObject({ mode, oneServer, connected: false });
  });

  it("turns connected once the auth state says so, whatever the build", async () => {
    fakeAPI({ "/api/v1/auth/state": CONNECTED_STATE });
    const { result } = renderHook(() => useInstance());
    await act(() => fetchAuthState());
    expect(result.current).toMatchObject({ mode: "connected", oneServer: true, connected: true });
  });

  it("stays the build's mode when the answer has no recovery", async () => {
    fakeAPI({ "/api/v1/auth/state": { ...CONNECTED_STATE, recovery: null } });
    const { result } = renderHook(() => useInstance());
    await act(() => fetchAuthState());
    expect(result.current.mode).toBe("standalone");
  });

  it("keeps an app made from a template from being edited on a connected server only", async () => {
    const { result } = renderHook(() => useInstance());
    expect(result.current.canEditApp({ templateId: "t1" })).toBe(true);
    fakeAPI({ "/api/v1/auth/state": CONNECTED_STATE });
    await act(() => fetchAuthState());
    expect(result.current.canEditApp({ templateId: "t1" })).toBe(false);
    expect(result.current.canEditApp({})).toBe(true);
  });
});
