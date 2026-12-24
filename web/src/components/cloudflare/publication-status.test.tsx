import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { PublicationStatus } from "@/components/cloudflare/publication-status";
import { dnsRecord, publication } from "@/test/cloudflare";

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast }));
beforeEach(() => toast.error.mockReset());

const all = () => ({ onReplace: vi.fn(async () => {}), onPublish: vi.fn(async () => {}), onRetry: vi.fn(async () => {}) });
const buttons = () => screen.queryAllByRole("button").map((b) => b.textContent);

describe("PublicationStatus", () => {
  it("a live address has a word and nothing to press", () => {
    render(<PublicationStatus publication={publication()} {...all()} />);
    expect(screen.getByText("Live")).toBeInTheDocument();
    expect(buttons()).toEqual([]);
  });

  it("an offline server says what happens next", () => {
    render(<PublicationStatus publication={publication({ status: "offline" })} {...all()} />);
    expect(screen.getByText("Server is offline")).toBeInTheDocument();
    expect(screen.getByText(/once the server is back online/)).toBeInTheDocument();
    expect(buttons()).toEqual([]);
  });

  it("shows what holds an address up beside any status, with Retry", async () => {
    const on = all();
    render(<PublicationStatus publication={publication({ status: "publishing", error: "Cloudflare is limiting requests. Winterflow tries again in 2 minutes." })} {...on} />);
    expect(screen.getByText("Publishing")).toBeInTheDocument();
    expect(screen.getByText("Cloudflare is limiting requests. Winterflow tries again in 2 minutes.")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry blog.example.com" }));
    expect(on.onRetry).toHaveBeenCalledOnce();
  });

  it("an error is its text with Retry, only for a caller that can retry", () => {
    const p = publication({ status: "error", error: "The port could not be reached." });
    const { rerender } = render(<PublicationStatus publication={p} {...all()} />);
    expect(screen.getByText("The port could not be reached.")).toBeInTheDocument();
    expect(buttons()).toEqual(["Retry"]);
    rerender(<PublicationStatus publication={p} />);
    expect(buttons()).toEqual([]);
  });

  it("says what it waits for, unless an error says more", () => {
    const { rerender } = render(<PublicationStatus publication={publication({ status: "publishing" })} />);
    expect(screen.getByText("Setting up the address at Cloudflare.")).toBeInTheDocument();
    rerender(<PublicationStatus publication={publication({ status: "connecting" })} />);
    expect(screen.getByText("Waiting for the server to connect to Cloudflare.")).toBeInTheDocument();
    rerender(<PublicationStatus publication={publication({ status: "connecting", error: "No space left." })} />);
    expect(screen.queryByText(/Waiting for the server/)).not.toBeInTheDocument();
  });

  it("a removal that fails warns that the address may still be reachable", () => {
    const { rerender } = render(<PublicationStatus publication={publication({ status: "removing" })} {...all()} />);
    expect(screen.getByText("Removing")).toHaveAttribute("data-tone", "idle");
    expect(screen.queryByText(/still be reachable/)).not.toBeInTheDocument();
    rerender(<PublicationStatus publication={publication({ status: "removing", error: "Cloudflare could not be reached." })} {...all()} />);
    expect(screen.getByText("Removing")).toHaveAttribute("data-tone", "warn");
    expect(screen.getByText("It may still be reachable.")).toBeInTheDocument();
    expect(buttons()).toEqual(["Retry"]);
  });

  it("publishes an address nobody published", async () => {
    const on = all();
    render(<PublicationStatus publication={publication({ status: "unclaimed" })} {...on} />);
    expect(screen.getByText("Not published")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Publish blog.example.com" }));
    expect(on.onPublish).toHaveBeenCalledOnce();
  });

  it("asks before it replaces the records it shows, and sends just those", async () => {
    const on = all();
    const shown = [dnsRecord(), dnsRecord({ id: "r2", type: "AAAA", content: "2001:db8::7", proxied: true })];
    const { rerender } = render(<PublicationStatus publication={publication({ status: "conflict", conflict: shown })} {...on} />);
    expect(screen.getByText("Needs your OK")).toBeInTheDocument();
    expect(screen.getByText(/A 203\.0\.113\.7/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Replace records blog.example.com" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveAccessibleName("Replace the DNS records of blog.example.com?");
    expect(dialog).toHaveTextContent("Visitors will reach the app instead of what the records lead to now.");
    expect(dialog).toHaveTextContent("A 203.0.113.7");
    expect(dialog).toHaveTextContent("AAAA 2001:db8::7");
    expect(dialog).toHaveTextContent(/won't put .* back/);
    expect(on.onReplace).not.toHaveBeenCalled();
    // A read that lands meanwhile must not change what the person agrees to.
    rerender(
      <PublicationStatus publication={publication({ status: "conflict", conflict: [dnsRecord({ content: "203.0.113.99" })] })} {...on} />,
    );
    expect(dialog).toHaveTextContent("A 203.0.113.7");
    await userEvent.click(within(dialog).getByRole("button", { name: "Replace records" }));
    expect(on.onReplace).toHaveBeenCalledExactlyOnceWith(shown);
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
  });

  it("says to replace a record only where that can be done", () => {
    const p = publication({ status: "conflict", conflict: [dnsRecord()] });
    const { rerender } = render(<PublicationStatus publication={p} {...all()} />);
    expect(screen.getByText(/Replace the record to send visitors to this app/)).toBeInTheDocument();
    rerender(<PublicationStatus publication={p} />);
    expect(screen.getByText(/so it leads elsewhere\.$/)).toBeInTheDocument();
    expect(buttons()).toEqual([]);
  });

  it("doesn't pretend to replace once the caller can't any more", async () => {
    const p = publication({ status: "conflict", conflict: [dnsRecord()] });
    const { rerender } = render(<PublicationStatus publication={p} {...all()} />);
    await userEvent.click(screen.getByRole("button", { name: "Replace record blog.example.com" }));
    rerender(<PublicationStatus publication={p} />);
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Replace record" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
  });

  it("keeps the question open and says why when replacing fails", async () => {
    const on = all();
    on.onReplace.mockRejectedValue(new Error("The DNS records changed meanwhile."));
    render(<PublicationStatus publication={publication({ status: "conflict", conflict: [dnsRecord()] })} {...on} />);
    await userEvent.click(screen.getByRole("button", { name: "Replace record blog.example.com" }));
    await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Replace record" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.any(String), { description: "The DNS records changed meanwhile." }));
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  });
});
