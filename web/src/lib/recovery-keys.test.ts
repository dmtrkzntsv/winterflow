import { afterEach, describe, expect, it, vi } from "vitest";

import { ApiError } from "@/lib/api";
import { AgentFailure, DELIVERY_FAILED } from "@/lib/app-commands";
import {
  canGenerateKeys,
  createRecoveryKey,
  createRefused,
  deleteRecoveryKey,
  generateRecoveryKey,
  hashRecoveryKey,
  keyFile,
  keysOfMember,
  labelProblem,
  type RecoveryKey,
} from "@/lib/recovery-keys";
import { fakeAPI } from "@/test/fake-api";

afterEach(() => vi.unstubAllGlobals());

const key = (over: Partial<RecoveryKey>): RecoveryKey => ({
  id: "key-0000001",
  label: "",
  made_by: "ann@example.test",
  created_at: "2027-01-01T00:00:00Z",
  used_at: null,
  still_opens: true,
  ...over,
});

describe("recovery keys", () => {
  // The same vector as the Go side's test.
  it("hashes the canonical form as the server does", async () => {
    expect(await hashRecoveryKey("WFR-0011-ABCD-EFGH-JKMN-PQRS-TVWX")).toBe(
      "a68ffcaafdb520739f37c9c783426093387c10fa09f4d3702f3d33d1c03927bd",
    );
  });

  it("makes a key of 24 characters from the key alphabet, and its hash", async () => {
    const { shown, hash } = await generateRecoveryKey();
    expect(shown).toMatch(/^WFR(-[0-9A-HJKMNP-TV-Z]{4}){6}$/);
    expect(hash).toBe(await hashRecoveryKey(shown));
    expect((await generateRecoveryKey()).shown).not.toBe(shown);
  });

  it("uses all 120 random bits, five at a time", async () => {
    const real = globalThis.crypto;
    vi.stubGlobal("crypto", {
      subtle: real.subtle,
      getRandomValues: (b: Uint8Array) => {
        expect(b).toHaveLength(15);
        b.fill(0);
        b[0] = 0b00001_000; // 1, then 0
        b[14] = 0b000_11111; // the last character is Z
        return b;
      },
    });
    expect((await generateRecoveryKey()).shown).toBe("WFR-1000-0000-0000-0000-0000-000Z");
  });

  it("can't make one without Web Crypto's digest (plain HTTP)", () => {
    expect(canGenerateKeys()).toBe(true);
    vi.stubGlobal("crypto", { getRandomValues: () => {} });
    expect(canGenerateKeys()).toBe(false);
  });

  it("sends the hash, never the key", async () => {
    const api = fakeAPI({ "/api/v1/server/create-recovery-key": { request_id: "r1" } });
    const waitFor = vi.fn(async () => ({ type: "", ref: "r1", status: 0, payload: {} }));
    await createRecoveryKey(waitFor as never, "s1", { id: "key-0000001", label: "Phone", hash: "ab" });
    expect(api.posted("/api/v1/server/create-recovery-key")).toEqual([{ server_id: "s1", id: "key-0000001", label: "Phone", hash: "ab" }]);
  });

  it("tells a refusal from an unknown outcome", () => {
    expect(createRefused(new ApiError("bad", 400))).toBe(true);
    expect(createRefused(new AgentFailure("This server already has 20 unused recovery keys. Delete one first."))).toBe(true);
    expect(createRefused(new ApiError("busy", 503))).toBe(false);
    expect(createRefused(new AgentFailure(DELIVERY_FAILED))).toBe(false);
    expect(createRefused(new TypeError("Failed to fetch"))).toBe(false);
  });

  it("takes a key that is not there for a deleted one", async () => {
    fakeAPI({ "/api/v1/server/delete-recovery-key": { request_id: "r1" } });
    const answer = (error: string) => vi.fn(async () => ({ type: "", ref: "r1", status: 1, error })) as never;
    await expect(deleteRecoveryKey(answer("This server has no recovery key with this id."), "s1", "k")).resolves.toBeUndefined();
    await expect(deleteRecoveryKey(answer("The recovery keys are in use. Try again in a moment."), "s1", "k")).rejects.toThrow("in use");
  });

  it("writes the key with its server, addresses and fingerprint into the file", () => {
    const text = keyFile("WFR-1", "homelab", { enabled: true, urls: ["https://192.0.2.1:7443"], fingerprint: "AB:CD" });
    expect(text).toContain("WFR-1");
    expect(text).toContain("homelab");
    expect(text).toContain("https://192.0.2.1:7443");
    expect(text).toContain("AB:CD");
  });

  it("bounds a label as the server does, in bytes", () => {
    expect(labelProblem("a".repeat(100))).toBeNull();
    expect(labelProblem("ä".repeat(51))).toMatch(/100/);
  });

  it("finds the keys a member made, by email in any case or by id", () => {
    const keys = [
      key({ id: "a", made_by: "Bob@Example.test" }),
      key({ id: "b", made_by: "u-bob" }),
      key({ id: "c", made_by: "cli" }),
      key({ id: "d" }),
    ];
    const bob = { id: "u-bob", email: "bob@example.test" };
    const ann = { id: "u-ann", email: "ann@example.test" };
    expect(keysOfMember(keys, bob, [ann, bob])).toEqual({ sure: [keys[0], keys[1]], unsure: [] });
  });

  // A member who signs in through a provider has no address in the list.
  it("names the keys nobody else in the list made when the member's address isn't known", () => {
    const keys = [key({ id: "a", made_by: "bob@example.test" }), key({ id: "b", made_by: "cli" }), key({ id: "c" })];
    const bob = { id: "u-bob", email: "" };
    const ann = { id: "u-ann", email: "ann@example.test" };
    expect(keysOfMember(keys, bob, [ann, bob])).toEqual({ sure: [], unsure: [keys[0]] });
  });
});
