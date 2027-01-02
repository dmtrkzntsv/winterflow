import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { toast } from "sonner";

import { apiBase, isDistributed } from "@/config";
import { ApiError, apiFetch, createJsonClient, jsonPost, readApiError } from "@/lib/api";
import { loadAuthState } from "@/lib/auth-state";
import { backoffMs } from "@/lib/backoff";
import { readCloudState } from "@/lib/cloud-state";
import { isConnectedInstance } from "@/lib/instance";
import { withDeadline } from "@/lib/one-at-a-time";
import { AuthContext, LoginError, type LoginPayload } from "./auth-context-base";

// readProfile tells whether this browser has a session on an instance with
// accounts; a server that can't be asked reads as none.
async function readProfile(): Promise<boolean> {
  try {
    return (await apiFetch(`${apiBase}/api/v1/user/get-profile`)).ok;
  } catch (error) {
    console.error("Failed to check the session", error);
    return false;
  }
}

// A server that takes the read and never answers must not hold the page.
const PROFILE_MS = 10_000;

// askProfile is readProfile while it isn't known what the server is. A
// connected server has no such route, so only a 401 means signed out.
async function askProfile(): Promise<"in" | "out" | "unknown"> {
  try {
    const { ok, status } = await withDeadline(PROFILE_MS, (signal) => apiFetch(`${apiBase}/api/v1/user/get-profile`, { signal }));
    return ok ? "in" : status === 401 ? "out" : "unknown";
  } catch {
    return "unknown";
  }
}

// AuthProvider knows whether this browser has a session (the wf_session
// cookie, HttpOnly: it is probed, never read) and signs in and out.
export function AuthProvider({ children }: { children: ReactNode }) {
  const [isAuthenticated, setIsAuthenticated] = useState(false);
  const [checked, setChecked] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [keysLeft, setKeysLeft] = useState<number | null>(null);

  // A sign-in settles what the first check was asking: a late answer to that
  // one must not undo it.
  const settled = useRef(false);
  const enter = useCallback(() => {
    settled.current = true;
    setChecked(true);
    setIsAuthenticated(true);
  }, []);

  const login = useCallback(async ({ email, password }: LoginPayload) => {
    const res = await apiFetch(`${apiBase}/api/v1/auth/login`, jsonPost({ email, password }));
    if (!res.ok) throw new LoginError(res.status);
    enter();
  }, [enter]);

  const recover = useCallback(async (key: string) => {
    const { keys_left } = await createJsonClient(apiBase).call<{ keys_left: number }>("/api/v1/auth/recover", jsonPost({ key }));
    setKeysLeft(keys_left);
    enter();
  }, [enter]);
  const dismissKeysLeft = useCallback(() => setKeysLeft(null), []);

  const recheck = useCallback(async () => {
    if ((await readCloudState()) === "out") setIsAuthenticated(false);
  }, []);

  // signOut posts to path; the browser is signed out here whatever the
  // answer (a session the server no longer knows is gone anyway). Not on a
  // connected server: it answers 503 while it can't change its sessions, and
  // the next page load would be signed in again.
  const signOut = useCallback(async (path: string) => {
    try {
      const res = await apiFetch(`${apiBase}${path}`, { method: "POST" });
      if (!res.ok) throw new ApiError((await readApiError(res)).message, res.status);
    } catch (error) {
      console.error("Failed to sign out", error);
      if (isConnectedInstance() && !(error instanceof ApiError && error.status === 401)) {
        toast.error("You are still signed in. Try to sign out again in a moment.");
        return;
      }
    }
    setKeysLeft(null);
    setIsAuthenticated(false);
  }, []);
  const logout = useCallback(() => signOut("/api/v1/auth/logout"), [signOut]);
  const logoutAll = useCallback(() => signOut("/api/v1/user/logout-all"), [signOut]);

  useEffect(() => {
    let cancelled = false;
    const over = () => cancelled || settled.current;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const wait = (n: number) =>
      new Promise<void>((resolve) => {
        timer = setTimeout(resolve, backoffMs(n));
      });

    // A connected server has no accounts to ask for. Only its 401 means
    // signed out: a server that is busy or restarting is asked again.
    const probeConnected = async () => {
      for (let n = 0; !over(); n++) {
        const session = await readCloudState();
        if (over()) return;
        if (session !== "unknown") {
          setIsAuthenticated(session === "in");
          setRetrying(false);
          setChecked(true);
          return;
        }
        setRetrying(true);
        await wait(n);
      }
    };
    const probeProfile = async () => {
      const ok = await readProfile();
      if (over()) return;
      setIsAuthenticated(ok);
      setRetrying(false);
      setChecked(true);
    };

    const probe = async () => {
      // The cloud's own build never runs on a connected server.
      if (isDistributed) return probeProfile();
      let decided = false;
      for (let n = 0; !over(); n++) {
        const known = await loadAuthState().then(
          () => true,
          () => false,
        );
        if (over()) return;
        if (known) {
          if (isConnectedInstance()) return probeConnected();
          return decided ? undefined : probeProfile();
        }
        // What the server is isn't known. A session, or the lack of one,
        // can still be; the server is asked what it is until it says.
        if (!decided) {
          setRetrying(true);
          const session = await askProfile();
          if (over()) return;
          if (session !== "unknown") {
            decided = true;
            setIsAuthenticated(session === "in");
            setRetrying(false);
            setChecked(true);
          }
        }
        await wait(n);
      }
    };
    void probe();
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, []);

  const value = useMemo(
    () => ({
      isAuthenticated,
      checked,
      retrying,
      login,
      signedIn: enter,
      recover,
      keysLeft,
      dismissKeysLeft,
      recheck,
      logout,
      logoutAll,
    }),
    [isAuthenticated, checked, retrying, login, enter, recover, keysLeft, dismissKeysLeft, recheck, logout, logoutAll],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
