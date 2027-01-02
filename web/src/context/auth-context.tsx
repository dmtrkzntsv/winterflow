import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { toast } from "sonner";

import { apiBase, isDistributed } from "@/config";
import { ApiError, apiFetch, createJsonClient, jsonPost, readApiError } from "@/lib/api";
import { loadAuthState } from "@/lib/auth-state";
import { backoffMs } from "@/lib/backoff";
import { readCloudState } from "@/lib/cloud-state";
import { isConnectedInstance } from "@/lib/instance";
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

// AuthProvider knows whether this browser has a session (the wf_session
// cookie, HttpOnly: it is probed, never read) and signs in and out.
export function AuthProvider({ children }: { children: ReactNode }) {
  const [isAuthenticated, setIsAuthenticated] = useState(false);
  const [checked, setChecked] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [keysLeft, setKeysLeft] = useState<number | null>(null);

  const login = useCallback(async ({ email, password }: LoginPayload) => {
    const res = await apiFetch(`${apiBase}/api/v1/auth/login`, jsonPost({ email, password }));
    if (!res.ok) throw new LoginError(res.status);
    setIsAuthenticated(true);
  }, []);

  const recover = useCallback(async (key: string) => {
    const { keys_left } = await createJsonClient(apiBase).call<{ keys_left: number }>("/api/v1/auth/recover", jsonPost({ key }));
    setKeysLeft(keys_left);
    setChecked(true);
    setIsAuthenticated(true);
  }, []);
  const dismissKeysLeft = useCallback(() => setKeysLeft(null), []);

  const recheck = useCallback(async () => {
    if ((await readCloudState()) === "out") setIsAuthenticated(false);
  }, []);

  const signedIn = useCallback(() => setIsAuthenticated(true), []);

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
    let timer: ReturnType<typeof setTimeout> | undefined;
    const wait = (n: number) =>
      new Promise<void>((resolve) => {
        timer = setTimeout(resolve, backoffMs(n));
      });

    // A connected server has no accounts to ask for. Only its 401 means
    // signed out: a server that is busy or restarting is asked again.
    const probeConnected = async () => {
      for (let n = 0; !cancelled; n++) {
        const session = await readCloudState();
        if (cancelled) return;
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
      if (cancelled) return;
      setIsAuthenticated(ok);
      setChecked(true);
    };

    const probe = async () => {
      // The cloud's own build never runs on a connected server.
      if (isDistributed) return probeProfile();
      const known = await loadAuthState().then(
        () => true,
        () => false,
      );
      if (cancelled) return;
      if (known) return isConnectedInstance() ? probeConnected() : probeProfile();
      // What the server is isn't known: go on as the build's own kind, and
      // ask until it says.
      await probeProfile();
      for (let n = 0; !cancelled; n++) {
        await wait(n);
        if (cancelled) return;
        try {
          await loadAuthState();
        } catch {
          continue;
        }
        if (!cancelled && isConnectedInstance()) await probeConnected();
        return;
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
      signedIn,
      recover,
      keysLeft,
      dismissKeysLeft,
      recheck,
      logout,
      logoutAll,
    }),
    [isAuthenticated, checked, retrying, login, signedIn, recover, keysLeft, dismissKeysLeft, recheck, logout, logoutAll],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
