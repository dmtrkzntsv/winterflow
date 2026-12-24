import { PublicationStatus } from "@/components/cloudflare/publication-status";
import { CloudflareSettingsLink } from "@/components/cloudflare/settings-link";
import { publishHostname, replaceRecords, retryTunnel, type Publication, type PublicationsRead } from "@/lib/cloudflare";
import { cn } from "@/lib/utils";

// AppPublication is where one of an app's saved addresses stands at
// Cloudflare, with what the person can do about it. read is the page's one
// read of the app's publications.
export function AppPublication({ hostname, read, className }: { hostname: string; read: PublicationsRead; className?: string }) {
  const { answer, error, reload } = read;
  if (!answer) {
    if (!error) return null;
    return (
      <p role="alert" className={cn("text-xs text-destructive", className)}>
        Couldn't read this address's status.{" "}
        <button type="button" className="inline-flex items-center underline underline-offset-4 max-sm:min-h-10" onClick={() => void reload()}>
          Try again
        </button>
      </p>
    );
  }
  const p = answer.publications.find((x) => x.hostname === hostname);
  if (!p) {
    return <p className={cn("text-xs text-muted-foreground", className)}>The server hasn't reported this address yet.</p>;
  }
  const active = answer.state === "active";
  const then = (call: (p: Publication) => Promise<void>) => async () => {
    await call(p);
    await reload();
  };
  return (
    <div className={cn("space-y-1.5 text-xs", className)}>
      <PublicationStatus
        publication={p}
        onReplace={
          active
            ? async (records) => {
                await replaceRecords(p.server_id, p.hostname, records);
                await reload();
              }
            : undefined
        }
        onPublish={active ? then((x) => publishHostname(x.server_id, x.app_id, x.hostname)) : undefined}
        onRetry={active || answer.state === "disconnecting" ? then((x) => retryTunnel(x.server_id)) : undefined}
      />
      {p.status === "removing" ? (
        <p className="text-muted-foreground">Winterflow is taking this address down. After that you can publish it again.</p>
      ) : null}
      {p.status !== "live" && (p.status === "disconnected" || answer.state === "unauthorized") ? <CloudflareSettingsLink /> : null}
    </div>
  );
}
