import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";

import { apiBaseUrl } from "@/config";
import { useAuth } from "@/context/use-auth";
import { ProfileContext, type Profile } from "./profile-context-base";
import { apiFetch } from "@/lib/api";
import { useInstance } from "@/lib/instance";

const profileEndpoint = `${apiBaseUrl}/api/v1/user/get-profile`;

export function ProfileProvider({ children }: { children: ReactNode }) {
  const { isAuthenticated } = useAuth();
  // A connected server has no accounts to read: a recovery key signs in.
  const { connected } = useInstance();
  const hasAccount = isAuthenticated && !connected;
  const [profile, setProfile] = useState<Profile | null>(null);
  const [loading, setLoading] = useState(true);

  const refresh = useCallback(async () => {
    if (!hasAccount) {
      setProfile(null);
      setLoading(false);
      return;
    }
    setLoading(true);
    try {
      const res = await apiFetch(profileEndpoint, { credentials: "include" });
      const body = await res.json().catch(() => null);
      if (res.ok && body?.success) {
        setProfile(body.data as Profile);
      }
    } catch (e) {
      console.error("Failed to load profile", e);
    } finally {
      setLoading(false);
    }
  }, [hasAccount]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const value = useMemo(
    () => ({ profile, loading, refresh }),
    [profile, loading, refresh],
  );

  return (
    <ProfileContext.Provider value={value}>{children}</ProfileContext.Provider>
  );
}
