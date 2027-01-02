import { useEffect, useState } from "react";

import { isDistributed } from "@/config";
import { fetchAuthState, type AuthState } from "@/lib/auth-state";
import { backoffMs } from "@/lib/backoff";

// useAuthState is what a sign-in page knows of its server. The same build
// runs on a connected server, where a password or a sign-up form can only
// fail, so while the server can't say what it is, unreachable is set and it
// is asked again. The cloud is never one: a failed read there is final
// (failed), and the page goes on without it.
export function useAuthState() {
  const [state, setState] = useState<AuthState | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    const ctl = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const ask = async (n: number) => {
      try {
        const next = await fetchAuthState(ctl.signal);
        if (!ctl.signal.aborted) setState(next);
      } catch {
        if (ctl.signal.aborted) return;
        setFailed(true);
        if (!isDistributed) timer = setTimeout(() => void ask(n + 1), backoffMs(n));
      }
    };
    void ask(0);
    return () => {
      ctl.abort();
      clearTimeout(timer);
    };
  }, []);

  return { state, failed, unreachable: failed && state === null && !isDistributed };
}
