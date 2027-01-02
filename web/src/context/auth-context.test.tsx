import { act, render, screen, waitFor } from "@testing-library/react";
import { useEffect } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { AuthProvider } from "@/context/auth-context";
import { LoginError } from "@/context/auth-context-base";
import { useAuth } from "@/context/use-auth";
import { ApiError } from "@/lib/api";
import { resetAuthStateCache } from "@/lib/auth-state";
import { useCloudState } from "@/lib/cloud-state";
import { fakeAPI } from "@/test/fake-api";
import { CONNECTED_STATE } from "@/test/instance";

// ref holds the latest context value (set in an effect, not in render).
const ref: { current: ReturnType<typeof useAuth> | null } = { current: null };
function Probe() {
  const value = useAuth();
  useEffect(() => {
    ref.current = value;
  });
  return <p data-testid="state">{`${value.checked ? "checked" : "unknown"} ${value.isAuthenticated ? "in" : "out"}`}</p>;
}
const ctx = new Proxy({} as ReturnType<typeof useAuth>, {
  get: (_t, k) => (ref.current as unknown as Record<string | symbol, unknown>)[k],
});

const renderAuth = () =>
  render(
    <AuthProvider>
      <Probe />
    </AuthProvider>,
  );

const headerOf = (api: ReturnType<typeof fakeAPI>, path: string) => {
  const init = api.fetchMock.mock.calls.find(([u]) => String(u).endsWith(path))?.[1];
  return new Headers(init?.headers).get("X-Winterflow-Request");
};

afterEach(() => {
  resetAuthStateCache();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("AuthProvider", () => {
  it("is signed in when the profile reads", async () => {
    fakeAPI({ "/api/v1/user/get-profile": { user_id: "u1" } });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
  });

  it("is signed out on a 401", async () => {
    fakeAPI({ "/api/v1/user/get-profile": Object.assign(new Error("unauthorized"), { status: 401 }) });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked out"));
  });

  it("keeps asking while neither the state nor the profile can be read, and goes by the profile alone", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      let profile: unknown = Object.assign(new Error("busy"), { status: 503 });
      fakeAPI({ "/api/v1/auth/state": new Error("down"), "/api/v1/user/get-profile": () => profile });
      renderAuth();
      await waitFor(() => expect(ctx.retrying).toBe(true));
      expect(screen.getByTestId("state")).toHaveTextContent("unknown");
      profile = { user_id: "u1" };
      await act(() => vi.advanceTimersByTimeAsync(1_500));
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
      expect(ctx.retrying).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps a sign-in made while the first read of the profile was under way", async () => {
    let answer: (r: Response) => void = () => {};
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url.endsWith("/auth/state")) return Promise.reject(new Error("down"));
        if (url.endsWith("/get-profile")) return new Promise<Response>((done) => (answer = done));
        return Promise.resolve(new Response("{}"));
      }),
    );
    renderAuth();
    await waitFor(() => expect(vi.mocked(fetch).mock.calls.some(([u]) => String(u).endsWith("/get-profile"))).toBe(true));
    await act(() => ctx.login({ email: "ann@example.test", password: "secret" }));
    await act(async () => answer(new Response("{}", { status: 401 })));
    expect(screen.getByTestId("state")).toHaveTextContent("checked in");
  });

  // A server that takes the request and never answers it.
  it("says that it is trying again when the profile never answers either", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      vi.stubGlobal("fetch", vi.fn((_: string, init?: RequestInit) => new Promise((_ok, no) => init?.signal?.addEventListener("abort", () => no(new Error("aborted"))))));
      renderAuth();
      await act(() => vi.advanceTimersByTimeAsync(8_500));
      expect(ctx.retrying).toBe(true);
      await act(() => vi.advanceTimersByTimeAsync(12_000));
      expect(vi.mocked(fetch).mock.calls.filter(([u]) => String(u).endsWith("/auth/state"))).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("logs in with JSON and the app-request header", async () => {
    const api = fakeAPI({
      "/api/v1/user/get-profile": Object.assign(new Error("unauthorized"), { status: 401 }),
      "/api/v1/auth/login": { user: { id: "u1" } },
    });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked out"));
    await act(() => ctx.login({ email: "ann@example.test", password: "pw" }));
    expect(api.posted("/api/v1/auth/login")).toEqual([{ email: "ann@example.test", password: "pw" }]);
    expect(headerOf(api, "/api/v1/auth/login")).toBe("1");
    expect(screen.getByTestId("state")).toHaveTextContent("in");
  });

  it("throws a refused login as a LoginError with its status", async () => {
    fakeAPI({
      "/api/v1/user/get-profile": Object.assign(new Error("unauthorized"), { status: 401 }),
      "/api/v1/auth/login": Object.assign(new Error("bad"), { status: 401 }),
    });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked"));
    const err = await ctx.login({ email: "a@b", password: "x" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoginError);
    expect(err).toMatchObject({ status: 401 });
  });

  it.each([
    ["logout", "/api/v1/auth/logout"],
    ["logoutAll", "/api/v1/user/logout-all"],
  ] as const)("%s posts to %s and signs this browser out", async (method, path) => {
    const api = fakeAPI({ "/api/v1/user/get-profile": { user_id: "u1" }, [path]: null });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
    await act(() => ctx[method]());
    expect(api.calls.some((c) => c.path === path)).toBe(true);
    expect(headerOf(api, path)).toBe("1");
    expect(screen.getByTestId("state")).toHaveTextContent("out");
  });

  it("signs this browser out even when the server refuses", async () => {
    vi.spyOn(console, "error").mockImplementation(() => {});
    fakeAPI({ "/api/v1/user/get-profile": { user_id: "u1" }, "/api/v1/user/logout-all": new Error("down") });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
    await act(() => ctx.logoutAll());
    expect(screen.getByTestId("state")).toHaveTextContent("out");
  });

  it("records a session set elsewhere", async () => {
    fakeAPI({ "/api/v1/user/get-profile": Object.assign(new Error("unauthorized"), { status: 401 }) });
    renderAuth();
    await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked out"));
    act(() => ctx.signedIn());
    expect(screen.getByTestId("state")).toHaveTextContent("in");
  });

  describe("on a server connected to the cloud", () => {
    const CLOUD = { state: "connected", since: "2027-01-01T00:00:00Z", reason: "" };
    const refused = (status: number) => Object.assign(new Error("no"), { status });
    afterEach(() => vi.useRealTimers());

    it("asks for the cloud state, never for a profile", async () => {
      const api = fakeAPI({ "/api/v1/auth/state": CONNECTED_STATE, "/api/v1/console/get-cloud-state": CLOUD });
      renderAuth();
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
      expect(api.calls.map((c) => c.path)).toEqual(["/api/v1/auth/state", "/api/v1/console/get-cloud-state"]);
    });

    it("is signed out on a 401 only, and tries again on a 503", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      let answer: unknown = refused(503);
      fakeAPI({ "/api/v1/auth/state": CONNECTED_STATE, "/api/v1/console/get-cloud-state": () => answer });
      renderAuth();
      await waitFor(() => expect(ctx.retrying).toBe(true));
      expect(screen.getByTestId("state")).toHaveTextContent("unknown");
      answer = CLOUD;
      await act(() => vi.advanceTimersByTimeAsync(1_500));
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
      expect(ctx.retrying).toBe(false);

      answer = refused(503);
      await act(() => ctx.recheck!());
      expect(screen.getByTestId("state")).toHaveTextContent("checked in");
      answer = refused(401);
      await act(() => ctx.recheck!());
      expect(screen.getByTestId("state")).toHaveTextContent("checked out");
    });

    // It has no profile route: that 404 doesn't mean signed out.
    it("doesn't say signed out while the first read of its state fails", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      vi.spyOn(console, "error").mockImplementation(() => {});
      let state: unknown = refused(503);
      fakeAPI({ "/api/v1/auth/state": () => state, "/api/v1/console/get-cloud-state": CLOUD });
      renderAuth();
      await waitFor(() => expect(ctx.retrying).toBe(true));
      await act(() => vi.advanceTimersByTimeAsync(4_000));
      expect(screen.getByTestId("state")).toHaveTextContent("unknown");
      state = CONNECTED_STATE;
      await act(() => vi.advanceTimersByTimeAsync(8_000));
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
      expect(ctx.retrying).toBe(false);
    });

    it("signs in with a recovery key and remembers how many are left, in memory only", async () => {
      const api = fakeAPI({
        "/api/v1/auth/state": CONNECTED_STATE,
        "/api/v1/console/get-cloud-state": refused(401),
        "/api/v1/auth/recover": { keys_left: 2 },
      });
      const stored = vi.spyOn(Storage.prototype, "setItem");
      renderAuth();
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked out"));
      await act(() => ctx.recover!("wfr 0011"));
      expect(api.posted("/api/v1/auth/recover")).toEqual([{ key: "wfr 0011" }]);
      expect(headerOf(api, "/api/v1/auth/recover")).toBe("1");
      expect(screen.getByTestId("state")).toHaveTextContent("checked in");
      expect(ctx.keysLeft).toBe(2);
      expect(stored).not.toHaveBeenCalled();
      act(() => ctx.dismissKeysLeft!());
      expect(ctx.keysLeft).toBeNull();
    });

    it("throws a refused key with the server's words and status", async () => {
      fakeAPI({
        "/api/v1/auth/state": CONNECTED_STATE,
        "/api/v1/console/get-cloud-state": refused(401),
        "/api/v1/auth/recover": Object.assign(new Error("This recovery key does not work."), { status: 401 }),
      });
      renderAuth();
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked out"));
      const err = await ctx.recover!("x").catch((e: unknown) => e);
      expect(err).toBeInstanceOf(ApiError);
      expect(err).toMatchObject({ status: 401, message: "This recovery key does not work." });
    });

    // The session would still be there: saying "signed out" would be wrong.
    it("stays signed in when signing out did not go through", async () => {
      vi.spyOn(console, "error").mockImplementation(() => {});
      fakeAPI({
        "/api/v1/auth/state": CONNECTED_STATE,
        "/api/v1/console/get-cloud-state": CLOUD,
        "/api/v1/auth/logout": refused(503),
      });
      renderAuth();
      await waitFor(() => expect(screen.getByTestId("state")).toHaveTextContent("checked in"));
      await act(() => ctx.logout());
      expect(screen.getByTestId("state")).toHaveTextContent("in");
    });

    it("hands the cloud state on", async () => {
      fakeAPI({
        "/api/v1/auth/state": CONNECTED_STATE,
        "/api/v1/console/get-cloud-state": { ...CLOUD, state: "refused", reason: "The cloud no longer knows this server." },
      });
      function Cloud() {
        return <p data-testid="cloud">{useCloudState()?.reason}</p>;
      }
      render(
        <AuthProvider>
          <Cloud />
        </AuthProvider>,
      );
      expect(await screen.findByText("The cloud no longer knows this server.")).toBeInTheDocument();
    });
  });
});
