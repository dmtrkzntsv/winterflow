import { createContext } from "react";

export type InboxUnread = {
  // count is how many items the organization's Inbox holds that nobody
  // archived.
  count: number;
  // refresh reads the count again (after this browser archived or
  // restored items: the inbox notice reaches only the API process that
  // handled it).
  refresh: () => void;
};

export const InboxUnreadContext = createContext<InboxUnread | null>(null);
