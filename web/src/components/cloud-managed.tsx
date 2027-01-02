import type { ReactNode } from "react";
import { Cloud } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";

import { AuthHeading, AuthScreen } from "@/components/auth-screen";
import { EmptyState } from "@/components/empty-state";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { CLOUD_MANAGED, useInstance } from "@/lib/instance";

// CloudOnly is a page that a server connected to Winterflow cloud doesn't
// have: there its address says so instead. when narrows that to some of the
// page's addresses (New app's template form).
export function CloudOnly({
  title,
  when,
  children,
}: {
  title: string;
  when?: (search: URLSearchParams) => boolean;
  children: ReactNode;
}) {
  const { connected } = useInstance();
  const [search] = useSearchParams();
  if (!connected || (when && !when(search))) return children;
  return (
    <div className="space-y-6">
      <PageHeader title={title} />
      <EmptyState icon={Cloud} title={CLOUD_MANAGED} />
    </div>
  );
}

// CloudOnlyScreen is the same for a page outside the shell.
export function CloudOnlyScreen({ children }: { children: ReactNode }) {
  const { connected } = useInstance();
  if (!connected) return children;
  return (
    <AuthScreen>
      <div className="flex min-h-64 flex-col items-center justify-center gap-6">
        <AuthHeading title="Not available here" subtitle={CLOUD_MANAGED} />
        <Button asChild variant="outline" className="min-h-10">
          <Link to="/">Go to Apps</Link>
        </Button>
      </div>
    </AuthScreen>
  );
}
