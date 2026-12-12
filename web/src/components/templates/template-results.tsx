import { Button } from "@/components/ui/button";

// ResultCount is the line under a template search: how many it found.
export function ResultCount({ children }: { children: string }) {
  return <p aria-live="polite" className="text-sm text-muted-foreground">{children}</p>;
}

// ShowMore adds the next page of a long template list.
export function ShowMore({ onClick }: { onClick: () => void }) {
  return (
    <div className="flex justify-center">
      <Button type="button" variant="outline" onClick={onClick}>Show more</Button>
    </div>
  );
}

// NoMatches is a search that found nothing, with a way back to the list.
export function NoMatches({ query, onClear }: { query: string; onClear: () => void }) {
  return (
    <div className="flex flex-wrap items-center gap-3 rounded-xl border border-dashed px-4 py-6 text-sm">
      <p className="text-muted-foreground">No templates match “{query.trim()}”.</p>
      <Button type="button" size="sm" variant="outline" onClick={onClear}>Clear search</Button>
    </div>
  );
}
