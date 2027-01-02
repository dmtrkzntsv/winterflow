import { useSyncExternalStore } from "react";

import { isStandalone } from "@/config";
import { TUNNEL } from "@/types/app-config";

// One bundle serves a standalone Winterflow and the local UI of a server
// connected to Winterflow cloud, so which of them it runs on comes from the
// server: GET /api/v1/auth/state answers `recovery` on a connected one only.
// Until it answered, and when it doesn't, it is what the build is for.
export type InstanceMode = "standalone" | "distributed" | "connected";

// Recovery is what the sign-in page of a connected server needs: whether a
// recovery key can sign in, and the server's name.
export type Recovery = { usableKeys: boolean; serverName: string; command: string };

export type Instance = {
  mode: InstanceMode;
  // connected: this is the local UI of a server the cloud manages.
  connected: boolean;
  // oneServer: there is this one server; none is added or switched to.
  oneServer: boolean;
  // appLimit is why this server refuses some changes to an app, null when it
  // refuses none (see AppLimit).
  appLimit: (app: LimitedApp) => AppLimit;
  // canEditApp: false for an app made from a template, which is changed
  // where its template is.
  canEditApp: (app: LimitedApp) => boolean;
};

type LimitedApp = { templateId?: string; domains?: readonly { via?: string }[] };

// AppLimit is what the cloud owns of an app on a connected server. An app
// made from a template only starts, stops, restarts and backs up here. One
// with a Cloudflare address is edited here as long as that address stays as
// it is; a rollback or a delete could take it away, so they are refused.
export type AppLimit = null | "template" | "tunnel";

// APP_LIMITS is the sentence in place of the controls a limit takes away.
export const APP_LIMITS = {
  template: "This app was made from a template. Change it in Winterflow cloud.",
  tunnel: "This app has a Cloudflare address. Roll it back or delete it in Winterflow cloud.",
} as const;

const noLimit = () => null;
const connectedLimit = (app: LimitedApp): AppLimit =>
  app.templateId ? "template" : (app.domains ?? []).some((d) => d.via === TUNNEL) ? "tunnel" : null;

const INSTANCES: Record<InstanceMode, Instance> = {
  standalone: { mode: "standalone", connected: false, oneServer: true, appLimit: noLimit, canEditApp: () => true },
  distributed: { mode: "distributed", connected: false, oneServer: false, appLimit: noLimit, canEditApp: () => true },
  connected: {
    mode: "connected",
    connected: true,
    oneServer: true,
    appLimit: connectedLimit,
    canEditApp: (app) => connectedLimit(app) !== "template",
  },
};

// CLOUD_MANAGED is the sentence in place of a page a connected server
// doesn't have (the server answers the same on their routes), and
// CHANGE_IN_CLOUD the one beside something it only shows.
export const CLOUD_MANAGED = "This is managed in Winterflow cloud.";
export const CHANGE_IN_CLOUD = "Change this in Winterflow cloud.";

// RULES_IN_CLOUD is beside the alert rules that a connected server shows, and
// CLOUD_NOTIFIES there and on its Inbox: the server raises alerts itself but sends nothing.
export const RULES_IN_CLOUD = "Managed in Winterflow cloud.";
// RULES_NOT_SENT is in place of "No rules yet." until the cloud sent a list, which may be empty.
export const RULES_NOT_SENT = "Winterflow cloud hasn't sent this server's rules yet.";
// CLOUD_WATCHES is on its "server down" rule: it can't say that of itself.
export const CLOUD_WATCHES = "Only Winterflow cloud watches for this.";
export const CLOUD_NOTIFIES =
  "Winterflow cloud sends the notifications. While it can't be reached, alerts only show here.";

let recovery: Recovery | null = null;
const listeners = new Set<() => void>();

// recordInstance keeps what the server said about itself (fetchAuthState
// calls it with every answer).
export function recordInstance(next: Recovery | null) {
  if (next?.usableKeys === recovery?.usableKeys && next?.serverName === recovery?.serverName && next?.command === recovery?.command) return;
  recovery = next;
  listeners.forEach((l) => l());
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

const currentMode = (): InstanceMode => (recovery ? "connected" : isStandalone ? "standalone" : "distributed");

export const isConnectedInstance = () => recovery !== null;

export function useInstance(): Instance {
  return INSTANCES[useSyncExternalStore(subscribe, currentMode)];
}

export function useRecovery(): Recovery | null {
  return useSyncExternalStore(subscribe, () => recovery);
}
