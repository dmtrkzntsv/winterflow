import { describe, expect, it } from "vitest";

import { joinHostname, splitHostname } from "@/lib/tunnel-hostname";

const ZONES = [
  { id: "1", name: "example.com", status: "active" },
  { id: "2", name: "lab.example.com", status: "active" },
  { id: "3", name: "example.org", status: "pending" },
];

describe("splitHostname", () => {
  it("reads the domain itself as an empty name", () => {
    expect(splitHostname("example.com", ZONES)).toEqual({ name: "", zone: "example.com" });
  });
  it("reads a name below its closest domain", () => {
    expect(splitHostname("blog.example.com", ZONES)).toEqual({ name: "blog", zone: "example.com" });
    expect(splitHostname("blog.lab.example.com", ZONES)).toEqual({ name: "blog", zone: "lab.example.com" });
  });
  it("keeps a deeper name whole: the server says why it can't be used", () => {
    expect(splitHostname("a.b.example.com", ZONES)).toEqual({ name: "a.b", zone: "example.com" });
  });
  it("knows no domain that is not listed, not active, or only ends alike", () => {
    expect(splitHostname("blog.example.net", ZONES)).toBeNull();
    expect(splitHostname("blog.example.org", ZONES)).toBeNull();
    expect(splitHostname("myexample.com", ZONES)).toBeNull();
    expect(splitHostname("", ZONES)).toBeNull();
  });
});

it("joinHostname is the reverse", () => {
  expect(joinHostname("blog", "example.com")).toBe("blog.example.com");
  expect(joinHostname("", "example.com")).toBe("example.com");
});
