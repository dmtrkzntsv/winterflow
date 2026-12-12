import { useState } from "react";

// PAGE_SIZE is how many results a long list shows at first, and how many
// more each "Show more" adds.
export const PAGE_SIZE = 24;

// usePaged shows the first `size` items, `size` more per showMore. A new
// resetKey (the search query) starts over at `size`; a new items array
// with the same key (a refresh) keeps what was opened.
export function usePaged<T>(items: readonly T[], resetKey: string, size = PAGE_SIZE) {
  const [state, setState] = useState({ key: resetKey, count: size });
  // A new key resets right here, during render (React's pattern for state
  // that follows a prop), so going back to an earlier query starts over too.
  if (state.key !== resetKey) setState({ key: resetKey, count: size });
  const count = state.key === resetKey ? state.count : size;
  return {
    visible: items.slice(0, count),
    hasMore: items.length > count,
    showMore: () => setState({ key: resetKey, count: count + size }),
  };
}

// resultCount says how many templates a list holds: "293 templates", or
// "12 matches for “wiki”" while searching.
export function resultCount(n: number, query: string): string {
  const q = query.trim();
  if (!q) return `${n} ${n === 1 ? "template" : "templates"}`;
  return `${n} ${n === 1 ? "match" : "matches"} for “${q}”`;
}
