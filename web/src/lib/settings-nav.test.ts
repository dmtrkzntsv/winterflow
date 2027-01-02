import { describe, expect, it } from "vitest";

import { settingsSections } from "@/lib/settings-nav";

const flat = (sections: ReturnType<typeof settingsSections>) =>
  sections.map((s) => [s.title, s.items.map((i) => [i.label, i.to])]);

describe("settingsSections", () => {
  it("lists the server's sections, then the organization's, then the account's", () => {
    expect(flat(settingsSections({ server: { id: "s1", name: "homelab" }, hasPassword: true }))).toEqual([
      [
        "Server · homelab",
        [
          ["Overview", "/server/s1/settings/general"],
          ["Agent", "/server/s1/settings/agent"],
          ["Domains", "/server/s1/settings/domains"],
          ["Storage", "/server/s1/settings/storages"],
          ["Docker", "/server/s1/settings/docker"],
        ],
      ],
      [
        "Organization",
        [
          ["Profile", "/settings/organization"],
          ["Members", "/settings/members"],
          ["Shared variables", "/settings/variables"],
          ["Cloudflare", "/settings/cloudflare"],
          ["Notifications", "/settings/notifications"],
        ],
      ],
      [
        "Account",
        [
          ["Password", "/settings/password"],
          ["API tokens", "/settings/tokens"],
        ],
      ],
    ]);
  });

  it("Domains is in the menu without ingress", () => {
    // Its page holds the switch that turns ingress on.
    const [server] = settingsSections({ server: { id: "s1", name: "homelab" }, hasPassword: true });
    expect(server.items.map((i) => i.label)).toEqual(["Overview", "Agent", "Domains", "Storage", "Docker"]);
  });

  it("has no server section without a server, and offers Set a password without local credentials", () => {
    const sections = settingsSections({ server: null, hasPassword: false });
    expect(sections.map((s) => s.title)).toEqual(["Organization", "Account"]);
    expect(sections[1].items.map((i) => [i.label, i.to])).toEqual([
      ["Set a password", "/settings/password"],
      ["API tokens", "/settings/tokens"],
    ]);
  });
});

describe("settingsSections of a disconnected server", () => {
  it("has the Overview, where it is removed, and nothing its agent would answer", () => {
    const server = { id: "s1", name: "homelab", recoveryKeys: true, disconnected: true };
    const [first, ...rest] = settingsSections({ server, hasPassword: true });
    expect(first.title).toBe("Server · homelab");
    expect(first.items.map((i) => i.label)).toEqual(["Overview"]);
    expect(rest.map((s) => s.title)).toEqual(["Organization", "Account"]);
  });
});

describe("settingsSections, account", () => {
  it("adds Sign-in methods with providers and Connected apps with the OAuth server", () => {
    const sections = settingsSections({ server: null, hasPassword: true, hasProviders: true, oauthServer: true });
    expect(sections[1].items.map((i) => [i.label, i.to])).toEqual([
      ["Password", "/settings/password"],
      ["Sign-in methods", "/settings/identities"],
      ["API tokens", "/settings/tokens"],
      ["Connected apps", "/settings/connected-apps"],
    ]);
  });

  it("on a connected server keeps the server's sections and the shared variables", () => {
    expect(
      flat(settingsSections({ server: { id: "s1", name: "homelab" }, hasPassword: false, hasProviders: true, oauthServer: true, connected: true })),
    ).toEqual([
      [
        "Server · homelab",
        [
          ["Overview", "/server/s1/settings/general"],
          ["Agent", "/server/s1/settings/agent"],
          ["Domains", "/server/s1/settings/domains"],
          ["Storage", "/server/s1/settings/storages"],
          ["Docker", "/server/s1/settings/docker"],
          ["Recovery keys", "/server/s1/settings/recovery-keys"],
        ],
      ],
      ["Winterflow cloud", [["Shared variables", "/settings/variables"]]],
    ]);
  });

  it("in the cloud offers recovery keys for a server that has them", () => {
    const [server] = settingsSections({ server: { id: "s1", name: "homelab", recoveryKeys: true }, hasPassword: true });
    expect(server.items.map((i) => i.label)).toContain("Recovery keys");
  });
});
