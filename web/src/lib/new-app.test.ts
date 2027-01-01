import { describe, expect, it } from "vitest";

import { composeStart, gitStart, parseNewAppSource, uniqueAppName, withHostPort } from "@/lib/new-app";
import { DEFAULT_COMPOSE } from "@/types/app-config";

describe("parseNewAppSource", () => {
  it("reads the three sources and nothing else", () => {
    expect(parseNewAppSource("template")).toBe("template");
    expect(parseNewAppSource("compose")).toBe("compose");
    expect(parseNewAppSource("git")).toBe("git");
    expect(parseNewAppSource("GIT")).toBeNull();
    expect(parseNewAppSource("")).toBeNull();
    expect(parseNewAppSource(null)).toBeNull();
  });
});

describe("starting states", () => {
  it("starts a compose app with the example file and one blank address", () => {
    const s = composeStart();
    expect(s.config.files.map((f) => f.filename)).toEqual(["compose.yml"]);
    expect(Object.values(s.files)).toEqual([DEFAULT_COMPOSE]);
    expect(s.config.ingress?.domains).toEqual([expect.objectContaining({ domain: "", upstream_port: "" })]);
    expect(s.config.source).toBeUndefined();
  });

  it("publishes the given host port, and moves it only while the file is untouched", () => {
    const s = composeStart(8123);
    const id = s.config.files[0].id;
    expect(s.files[id]).toContain('- "8123:80"');
    const moved = withHostPort(s, 8123, 8080);
    expect(moved.files[id]).toBe(DEFAULT_COMPOSE);
    expect(withHostPort(s, 8123, 8123)).toBe(s);
    const edited = { ...s, files: { [id]: s.files[id] + "# mine\n" } };
    expect(withHostPort(edited, 8123, 8080)).toBe(edited);
    expect(withHostPort(gitStart(), 8123, 8080).files).toEqual({});
  });

  it("starts a Git app with no files and the default source", () => {
    const s = gitStart();
    expect(s.config.files).toEqual([]);
    expect(s.files).toEqual({});
    expect(s.config.source).toEqual({ repo_url: "", branch: "main", compose_path: "", auto_update: true, poll_seconds: 120 });
  });
});

describe("uniqueAppName", () => {
  it("numbers a name already used on the server", () => {
    expect(uniqueAppName("Notes", [])).toBe("Notes");
    expect(uniqueAppName(" Notes ", ["notes"])).toBe("Notes 2");
    expect(uniqueAppName("Notes", ["Notes", "Notes 2", "Blog"])).toBe("Notes 3");
    expect(uniqueAppName("  ", ["x"])).toBe("");
  });
});
