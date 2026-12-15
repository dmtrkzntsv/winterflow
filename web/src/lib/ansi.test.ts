import { describe, expect, it } from "vitest";

import { stripAnsi } from "@/lib/ansi";

describe("stripAnsi", () => {
  it("drops colour codes and other CSI sequences", () => {
    expect(stripAnsi("", "\x1b[1;31mred\x1b[0m and \x1b[2K\x1b[Gplain\n")).toEqual({ text: "red and plain\n", carry: "" });
  });

  it("drops OSC sequences ended by BEL or ST, and two-byte escapes", () => {
    expect(stripAnsi("", "\x1b]0;title\x07a\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\b\x1b(Bc\x1b=d")).toEqual({
      text: "alinkbcd",
      carry: "",
    });
  });

  it("carries an escape cut at the end of a chunk to the next one", () => {
    const first = stripAnsi("", "ok \x1b[3");
    expect(first).toEqual({ text: "ok ", carry: "\x1b[3" });
    expect(stripAnsi(first.carry, "2mgreen\x1b[0m")).toEqual({ text: "green", carry: "" });
    const lone = stripAnsi("", "a\x1b");
    expect(lone).toEqual({ text: "a", carry: "\x1b" });
    expect(stripAnsi(lone.carry, "[0mb")).toEqual({ text: "b", carry: "" });
    const osc = stripAnsi("", "x\x1b]0;tit");
    expect(osc).toEqual({ text: "x", carry: "\x1b]0;tit" });
    expect(stripAnsi(osc.carry, "le\x07y")).toEqual({ text: "y", carry: "" });
  });

  it("gives up on an escape that never ends instead of hiding the output after it", () => {
    const long = "\x1b]" + "x".repeat(300);
    const out = stripAnsi("", long);
    expect(out.carry).toBe("");
    expect(out.text).toBe("]" + "x".repeat(300));
  });

  it("keeps line ends, tabs and text, and turns CR LF and lone CR into new lines", () => {
    expect(stripAnsi("", "a\tb\r\nc\rd\x08e")).toEqual({ text: "a\tb\nc\nde", carry: "" });
  });

  it("holds a CR cut at the end of a chunk until it knows whether LF follows", () => {
    const first = stripAnsi("", "a\r");
    expect(first).toEqual({ text: "a", carry: "\r" });
    expect(stripAnsi(first.carry, "\nb")).toEqual({ text: "\nb", carry: "" });
  });
});
