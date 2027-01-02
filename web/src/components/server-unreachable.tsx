import { cn } from "@/lib/utils";

// ServerUnreachable stands in for a page while the server it needs can't be
// asked; the caller keeps asking.
export function ServerUnreachable({ className }: { className?: string }) {
  return (
    <p role="status" className={cn("flex items-center justify-center p-6 text-center text-sm text-muted-foreground", className)}>
      The server can't be reached. Trying again.
    </p>
  );
}
