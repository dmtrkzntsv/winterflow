import { useState } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { TunnelHostnameField } from "@/components/cloudflare/tunnel-hostname-field";
import type { CloudflareZone } from "@/lib/cloudflare";

const ZONES: CloudflareZone[] = [
  { id: "1", name: "example.com", status: "active" },
  { id: "2", name: "lab.example.com", status: "active" },
  { id: "3", name: "example.net", status: "pending" },
];

function Harness({ initial, zones = ZONES }: { initial: string; zones?: CloudflareZone[] }) {
  const [value, setValue] = useState(initial);
  return (
    <>
      <TunnelHostnameField value={value} zones={zones} onChange={setValue} />
      <output>{value}</output>
    </>
  );
}
const value = () => screen.getByRole("status").textContent;
const name = () => screen.getByRole("textbox", { name: "Name" });
const domain = () => screen.getByRole("combobox", { name: "Domain" });

describe("TunnelHostnameField", () => {
  it("stays empty until something is chosen, and offers active domains only", () => {
    render(<Harness initial="" />);
    expect(value()).toBe("");
    expect(domain()).toHaveDisplayValue("Choose a domain");
    expect([...domain().querySelectorAll("option")].map((o) => o.textContent)).toEqual(["Choose a domain", "example.com", "lab.example.com"]);
  });

  it("takes the first domain with a typed name, and is empty again without it", async () => {
    const user = userEvent.setup();
    render(<Harness initial="" />);
    await user.type(name(), "Blog");
    expect(value()).toBe("blog.example.com");
    await user.clear(name());
    expect(value()).toBe("");
  });

  it("a chosen domain with no name is the domain itself", async () => {
    const user = userEvent.setup();
    render(<Harness initial="" />);
    await user.selectOptions(domain(), "example.com");
    expect(value()).toBe("example.com");
    await user.type(name(), "blog");
    await user.selectOptions(domain(), "lab.example.com");
    expect(value()).toBe("blog.lab.example.com");
    await user.clear(name());
    expect(value()).toBe("lab.example.com");
  });

  it("keeps the domain while a name is typed that starts another domain", async () => {
    const user = userEvent.setup();
    render(<Harness initial="example.com" />);
    await user.type(name(), "laboratory");
    expect(name()).toHaveValue("laboratory");
    expect(value()).toBe("laboratory.example.com");
  });

  it("takes a whole address pasted as the name", async () => {
    const user = userEvent.setup();
    render(<Harness initial="" />);
    await user.click(name());
    await user.paste("shop.lab.example.com");
    expect(value()).toBe("shop.lab.example.com");
    expect(name()).toHaveValue("shop");
    expect(domain()).toHaveValue("lab.example.com");
  });

  it("shows https:// in front, and drops it from a pasted address", async () => {
    const user = userEvent.setup();
    render(<Harness initial="" />);
    expect(screen.getByText("https://")).toBeInTheDocument();
    await user.click(name());
    await user.paste("https://Blog.lab.example.com/");
    expect(value()).toBe("blog.lab.example.com");
    expect(name()).toHaveValue("blog");
    expect(domain()).toHaveValue("lab.example.com");
  });

  it("drops https:// typed by hand", async () => {
    const user = userEvent.setup();
    render(<Harness initial="" />);
    await user.type(name(), "https://blog");
    expect(value()).toBe("blog.example.com");
  });

  it("shows an address on an unlisted domain as text, keeping the field while it is typed in", async () => {
    const user = userEvent.setup();
    render(<Harness initial="blog.example.net" />);
    const text = screen.getByRole("textbox", { name: "Hostname" });
    expect(text).toHaveValue("blog.example.net");
    await user.clear(text);
    await user.type(text, "blog.example.com");
    expect(text).toHaveFocus();
    expect(value()).toBe("blog.example.com");
    await user.tab();
    expect(name()).toHaveValue("blog");
    expect(domain()).toHaveFocus();
  });

  it("moves an address on an unlisted domain to a listed one", async () => {
    const user = userEvent.setup();
    render(<Harness initial="blog.example.net" />);
    await user.selectOptions(domain(), "example.com");
    expect(value()).toBe("blog.example.com");
  });

  it("turns a stored address into name and domain once the domains arrive, writing nothing", () => {
    const { rerender } = render(<TunnelHostnameField value="blog.example.com" zones={[]} onChange={() => expect.unreachable()} />);
    expect(screen.getByRole("textbox", { name: "Hostname" })).toHaveValue("blog.example.com");
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    rerender(<TunnelHostnameField value="blog.example.com" zones={ZONES} onChange={() => expect.unreachable()} />);
    expect(name()).toHaveValue("blog");
  });
});
