// inboxBadge is the sidebar badge text for the Inbox's count.
export function inboxBadge(count: number): string {
  return count > 99 ? "99+" : String(count);
}

// upToCutoff says whether an event is at or before the cutoff of Archive
// all in the history's order (time, then id), the order the server
// archives by: an event of the same second that sorts after it stays.
export function upToCutoff(e: { created_at: string; id: string }, cutoff: { created_at: string; id: string }): boolean {
  return e.created_at < cutoff.created_at || (e.created_at === cutoff.created_at && e.id <= cutoff.id);
}

// newestOf is the newest event in the history's order (time, then id), or
// null for none: a live read may put an older event on top of the list.
export function newestOf<T extends { created_at: string; id: string }>(events: T[]): T | null {
  let newest: T | null = null;
  for (const e of events) if (!newest || !upToCutoff(e, newest)) newest = e;
  return newest;
}
