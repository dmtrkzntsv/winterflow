import { useEffect } from "react";
import { toast } from "sonner";

import { useNotifications } from "@/context/use-notifications";
import { ALERT_NOTIFICATION, isWarning, type AlertNotice } from "@/lib/alerts";
import { noticeTitle } from "@/lib/alert-text";

// AlertToasts shows a toast for every alert transition pushed over SSE
// while the app is open: red when one fires, green when it resolves. A
// settings warning is amber, and a problem's end says it is resolved.
export function AlertToasts() {
  const { subscribe } = useNotifications();
  useEffect(
    () =>
      subscribe((n) => {
        if (n.type !== ALERT_NOTIFICATION || !n.payload) return;
        const notice = n.payload as AlertNotice;
        // An older API sends no metric: its notices are a rule's.
        const title = notice.metric ? noticeTitle(notice) : notice.title;
        if (notice.kind !== "fired") toast.success(title);
        else if (notice.metric && isWarning(notice)) toast.warning(title);
        else toast.error(title);
      }),
    [subscribe],
  );
  return null;
}
