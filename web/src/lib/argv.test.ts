import { describe, expect, it } from "vitest";

import { splitArgv } from "@/lib/argv";

describe("splitArgv", () => {
  it("splits like a shell, with quotes and backslashes only", () => {
    expect(splitArgv(`php occ user:add "Ann B" it\\'s`)).toEqual({ argv: ["php", "occ", "user:add", "Ann B", "it's"] });
    expect(splitArgv("a  b")).toEqual({ argv: ["a", "b"] });
    expect(splitArgv(" \ta\n b ")).toEqual({ argv: ["a", "b"] });
    expect(splitArgv("")).toEqual({ argv: [] });
    expect(splitArgv("   ")).toEqual({ argv: [] });
  });

  it("expands nothing: variables, pipes and globs stay as typed", () => {
    expect(splitArgv("$HOME | ls *")).toEqual({ argv: ["$HOME", "|", "ls", "*"] });
    expect(splitArgv("echo $(id) `id` ~ a;b")).toEqual({ argv: ["echo", "$(id)", "`id`", "~", "a;b"] });
  });

  it("keeps single quotes literal and reads \\\" and \\\\ in double quotes", () => {
    expect(splitArgv(`'a \\ "b"'`)).toEqual({ argv: [`a \\ "b"`] });
    expect(splitArgv(`"say \\"hi\\" \\\\ \\n"`)).toEqual({ argv: [`say "hi" \\ \\n`] });
    expect(splitArgv(`--name="Ann B"x'y z'`)).toEqual({ argv: ["--name=Ann Bxy z"] });
  });

  it("gives empty quotes an empty argument", () => {
    expect(splitArgv(`a "" ''`)).toEqual({ argv: ["a", "", ""] });
  });

  it("lets a backslash escape the next character outside quotes, and keeps a trailing one", () => {
    expect(splitArgv("a\\ b c")).toEqual({ argv: ["a b", "c"] });
    expect(splitArgv('\\"x')).toEqual({ argv: ['"x'] });
    expect(splitArgv("a \\")).toEqual({ argv: ["a", "\\"] });
  });

  it("refuses an unclosed quote", () => {
    expect(splitArgv(`say "x`)).toEqual({ error: "unclosed quote" });
    expect(splitArgv(`say 'x`)).toEqual({ error: "unclosed quote" });
    expect(splitArgv(`say "x\\"`)).toEqual({ error: "unclosed quote" });
  });
});
