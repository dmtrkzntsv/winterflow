import type { ReactNode } from "react";
import { vi } from "vitest";

import { NotificationsContext, type Notification } from "@/context/notifications-context-base";
import type { LocalConsole, RecoveryKey } from "@/lib/recovery-keys";
import { fakeAPI } from "@/test/fake-api";

export const LOCAL_UI: LocalConsole = {
  enabled: true,
  urls: ["https://192.0.2.7:7443"],
  fingerprint: "AB:CD:EF:01",
  command: "sudo /opt/wf/winterflow-agent recovery-key",
};

export const recoveryKey = (over: Partial<RecoveryKey> = {}): RecoveryKey => ({
  id: "k1",
  label: "Safe",
  made_by: "ann@example.test",
  made_by_id: "u-ann",
  created_at: "2026-12-30T10:00:00Z",
  used_at: null,
  still_opens: true,
  ...over,
});

type Answer = Partial<Notification> | Error;
type Body = { server_id: string; id: string; label: string; hash: string };

// fakeAgent answers the recovery key routes as an agent does: 202 with a
// request id, then the result over the event stream. keys is each server's
// list, which a delete that succeeds shortens and a test may change; create
// and remove answer one command (an Error rejects the wait, as a timeout
// does).
export function fakeAgent(
  opts: {
    keys?: Record<string, RecoveryKey[] | Error>;
    console?: LocalConsole;
    create?: (body: Body) => Answer;
    remove?: (body: Body) => Answer;
    routes?: Record<string, unknown>;
  } = {},
) {
  const keys = { ...opts.keys };
  const answers = new Map<string, Answer>();
  let n = 0;
  const dispatched = (answer: Answer) => {
    const request_id = "req-" + ++n;
    answers.set(request_id, answer);
    return { request_id };
  };
  const api = fakeAPI({
    "/api/v1/server/get-recovery-keys": (_: unknown, q: URLSearchParams) => {
      const list = keys[q.get("server_id") ?? ""] ?? [];
      return dispatched(list instanceof Error ? list : { payload: { keys: list, console: opts.console ?? LOCAL_UI } });
    },
    "/api/v1/server/create-recovery-key": (body: unknown) => dispatched(opts.create?.(body as Body) ?? {}),
    "/api/v1/server/delete-recovery-key": (body: unknown) => {
      const { server_id, id } = body as Body;
      const answer = opts.remove?.(body as Body) ?? {};
      const list = keys[server_id];
      if (Array.isArray(list) && !(answer instanceof Error) && !answer.status) keys[server_id] = list.filter((k) => k.id !== id);
      return dispatched(answer);
    },
    ...opts.routes,
  });
  const waitFor = vi.fn(async (ref: string): Promise<Notification> => {
    const answer = answers.get(ref);
    if (answer instanceof Error) throw answer;
    return { type: "result", ref, status: 0, ...answer };
  });
  const value = { connected: true, subscribe: () => () => {}, waitFor };
  const Provider = ({ children }: { children: ReactNode }) => (
    <NotificationsContext.Provider value={value}>{children}</NotificationsContext.Provider>
  );
  return { ...api, keys, waitFor, Provider };
}
