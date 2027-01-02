import { KeyRound, X } from "lucide-react";
import { Link } from "react-router-dom";

import { Button } from "@/components/ui/button";
import { useAuth } from "@/context/use-auth";
import { useServers } from "@/context/use-servers";
import { useInstance } from "@/lib/instance";
import { serverSettingsPath } from "@/lib/routes";

// KeysLeftLine is shown after a sign-in with a recovery key, which spent
// it: how many the server has left, and the way to another one.
export function KeysLeftLine() {
  const { connected } = useInstance();
  return connected ? <Line /> : null;
}

function leftText(left: number): string {
  if (left === 0) return "No recovery keys left. Make one before you sign out.";
  return left === 1 ? "1 recovery key left." : `${left} recovery keys left.`;
}

function Line() {
  const { keysLeft, dismissKeysLeft } = useAuth();
  const { activeServerId } = useServers();
  if (keysLeft === null || keysLeft === undefined) return null;
  return (
    <div data-testid="keys-left" className="flex items-center gap-3 rounded-xl border px-4 py-2 text-sm">
      <KeyRound className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      <p className="min-w-0 flex-1">
        {leftText(keysLeft)}{" "}
        {activeServerId ? (
          <Link to={serverSettingsPath(activeServerId, "recovery-keys")} className="font-medium underline underline-offset-2">
            {keysLeft === 0 ? "Make a key" : "Make another"}
          </Link>
        ) : null}
      </p>
      <Button variant="ghost" size="icon" className="size-10 shrink-0 sm:size-8" aria-label="Dismiss" onClick={dismissKeysLeft}>
        <X className="size-4" />
      </Button>
    </div>
  );
}
