import { act } from "@testing-library/react";

import { recordInstance } from "@/lib/instance";

// CONNECTED_STATE is what GET /api/v1/auth/state answers on a server
// connected to Winterflow cloud.
export const CONNECTED_STATE = {
  bootstrap: false,
  registration_enabled: false,
  providers: [],
  oauth_server: false,
  recovery: { usable_keys: true, server_name: "homelab" },
};

// connectInstance makes the UI the one of a connected server (test/setup.ts
// forgets it after each test).
export function connectInstance(recovery: { usableKeys?: boolean; serverName?: string } = {}) {
  act(() => recordInstance({ usableKeys: true, serverName: "homelab", ...recovery }));
}
