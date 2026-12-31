import { useCallback, useEffect, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { toast } from "sonner";

import { connectGrant, returnError, type CloudflareAccount } from "@/lib/cloudflare";

// CloudflareReturn is a sign-in at Cloudflare this page was opened with.
export type CloudflareReturn = {
  // phase: "" when there is none (any more), "back" until connect is
  // called, "checking" while the account is being connected, "choosing" when
  // the person has to say which one.
  phase: "" | "back" | "checking" | "choosing";
  accounts: CloudflareAccount[];
  // error is why it failed, or why a choice was refused.
  error: string;
  // connect connects the account, or the one chosen.
  connect: (accountId?: string) => Promise<void>;
  clear: () => void;
};

// useCloudflareReturn takes what Cloudflare's answer put in the address, once,
// and out of the address: reloading the page must not use it again.
export function useCloudflareReturn(onConnected: () => void | Promise<void>): CloudflareReturn {
  const [params, setParams] = useSearchParams();
  const [grant] = useState(() => params.get("grant") ?? "");
  const [state, setState] = useState<Pick<CloudflareReturn, "phase" | "accounts" | "error">>(() => {
    const code = params.get("cloudflare_error");
    return { phase: grant ? "back" : "", accounts: [], error: code ? returnError(code) : "" };
  });
  const busy = useRef(false);

  const dirty = params.has("grant") || params.has("cloudflare_error");
  useEffect(() => {
    if (!dirty) return;
    setParams(
      (p) => {
        p.delete("grant");
        p.delete("cloudflare_error");
        return p;
      },
      { replace: true },
    );
  }, [dirty, setParams]);

  const connect = async (accountId?: string) => {
    if (busy.current) return;
    busy.current = true;
    setState((s) => ({ ...s, phase: "checking", error: "" }));
    try {
      const accounts = await connectGrant(grant, accountId);
      if (accounts.length > 0) {
        setState({ phase: "choosing", accounts, error: "" });
        return;
      }
      toast.success("Cloudflare connected");
      // Still "checking" while the page reads the connection again: it must
      // not offer to connect meanwhile.
      await onConnected();
      setState({ phase: "", accounts: [], error: "" });
    } catch (e) {
      const error = e instanceof Error && e.message ? e.message : "Couldn't connect. Try again.";
      setState((s) => ({ ...s, phase: s.accounts.length > 0 ? "choosing" : "", error }));
    } finally {
      busy.current = false;
    }
  };

  const clear = useCallback(() => setState({ phase: "", accounts: [], error: "" }), []);
  return { ...state, connect, clear };
}
