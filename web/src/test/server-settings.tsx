import type { ReactNode } from "react";
import { act, render } from "@testing-library/react";
import { vi } from "vitest";

import type { SectionProps } from "@/components/server-settings/section-state";
import { NotificationsContext, type Notification, type NotificationHandler } from "@/context/notifications-context-base";
import { useServerSettings } from "@/hooks/use-server-settings";
import type { ServerSettingsAnswer } from "@/lib/server-settings";
import { fakeAPI } from "@/test/fake-api";

// settingsAnswer is a get-settings answer of an agent that knows every
// section, with over replacing parts of it.
export function settingsAnswer(over: Partial<ServerSettingsAnswer> = {}): ServerSettingsAnswer {
  return {
    settings: {
      exec: { timeout_seconds: 300, output_bytes: 1 << 20, per_app: 5, per_server: 50 },
      backups: { retention_days: 180 },
      monitoring: { enabled: true, disk_interval_minutes: 60 },
      ports: { low: 20000, high: 29999 },
      ingress: { enabled: true, acme_email: "", rate_limit_rps: 50, rate_limit_burst: 100, trusted_proxies: [] },
    },
    problems: [],
    bases: { exec: "b-exec", backups: "b-backups", monitoring: "b-monitoring", ports: "b-ports", ingress: "b-ingress" },
    ingress: { running: true, http_port: 80, https_port: 443 },
    monitoring: { metrics: true, disk_scan: true },
    updated_at: "2026-12-15T09:00:00Z",
    ...over,
  };
}

// renderSection renders a settings section the way its page does (one
// useServerSettings read of server s1) against a fake API whose stored
// answer a test can change, then announce with changed().
export function renderSection(
  section: (props: SectionProps) => ReactNode,
  opts: { answer?: ServerSettingsAnswer; online?: boolean; supported?: boolean } = {},
) {
  const holder = { answer: opts.answer ?? settingsAnswer() };
  const api = fakeAPI({
    "/api/v1/server/get-settings": () => holder.answer,
    "/api/v1/server/update-settings": { request_id: "save" },
  });
  const waitFor = vi.fn<(ref: string, timeoutMs?: number) => Promise<Notification>>(() => new Promise(() => {}));
  const handlers = new Set<NotificationHandler>();
  const value = {
    connected: true,
    subscribe: (h: NotificationHandler) => {
      handlers.add(h);
      return () => {
        handlers.delete(h);
      };
    },
    waitFor,
  };
  function Harness() {
    const state = useServerSettings("s1");
    return <>{section({ serverId: "s1", state, online: opts.online ?? true, supported: opts.supported ?? true })}</>;
  }
  const view = render(
    <NotificationsContext.Provider value={value}>
      <Harness />
    </NotificationsContext.Provider>,
  );
  return {
    ...view,
    api,
    waitFor,
    saved: () => api.posted("/api/v1/server/update-settings"),
    // stored stores a new answer without telling the page.
    stored: (answer: ServerSettingsAnswer) => {
      holder.answer = answer;
    },
    // changed stores a new answer and sends the server_settings event.
    changed: (answer: ServerSettingsAnswer) => {
      holder.answer = answer;
      act(() => handlers.forEach((h) => h({ type: "server_settings", ref: "", payload: { server_id: "s1" } })));
    },
  };
}
