import { createContext } from "react";

export type InboxUnread = {
  // count is how many items the organization's Inbox holds that nobody
  // archived.
  count: number;
};

export const InboxUnreadContext = createContext<InboxUnread | null>(null);
