import { useContext } from "react";

import { InboxUnreadContext, type InboxUnread } from "@/context/inbox-unread-context-base";

// Outside an InboxUnreadProvider the Inbox counts nothing.
const NONE: InboxUnread = { count: 0, refresh: () => {} };

// useInboxUnread is the shell's Inbox count (the sidebar badge): the items
// in the Inbox that nobody archived.
export function useInboxUnread(): InboxUnread {
  return useContext(InboxUnreadContext) ?? NONE;
}
