// inboxBadge is the sidebar badge text for the Inbox's count.
export function inboxBadge(count: number): string {
  return count > 99 ? "99+" : String(count);
}
