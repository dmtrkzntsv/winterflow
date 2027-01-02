import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, expect, it, vi } from "vitest";

import { DisconnectedNotice, WhileInCloud } from "@/components/disconnected";
import { NewAppDialogProvider } from "@/components/new-app/new-app-dialog-provider";
import { useNewAppOpener } from "@/components/new-app/new-app-opener";

const state = vi.hoisted(() => ({ server: { id: "s1", disconnectedAt: null } as { id: string; disconnectedAt: string | null } }));
vi.mock("@/context/use-servers", () => ({ useServers: () => ({ activeServer: state.server, activeServerId: state.server.id }) }));
vi.mock("@/components/new-app/use-new-app-dialog", () => ({ useNewAppDialog: () => ({ open: () => {}, dialog: null }) }));

const LEFT = () => new Date(Date.now() - 2 * 3_600_000).toISOString();

beforeEach(() => {
  state.server = { id: "s1", disconnectedAt: null };
});

it("says since when a server is disconnected, and why what is shown stays as it is", () => {
  render(<DisconnectedNotice at={LEFT()} />);
  expect(screen.getByText("This server was disconnected 2 hours ago. Winterflow keeps its history and no longer manages it.")).toBeInTheDocument();
});

it("shows a page of the server's agent only while the server is in the cloud", () => {
  const page = () => (
    <MemoryRouter>
      <WhileInCloud title="Domains">
        <p>the page</p>
      </WhileInCloud>
    </MemoryRouter>
  );
  const { rerender } = render(page());
  expect(screen.getByText("the page")).toBeInTheDocument();
  state.server = { id: "s1", disconnectedAt: LEFT() };
  rerender(page());
  expect(screen.queryByText("the page")).not.toBeInTheDocument();
  expect(screen.getByRole("heading", { level: 1, name: "Domains" })).toBeInTheDocument();
  expect(screen.getByText(/^This server was disconnected/)).toBeInTheDocument();
});

// The sidebar hides its New app without an opener.
it("gives no New app opener on a disconnected server", async () => {
  const Opener = () => {
    const open = useNewAppOpener();
    return open ? <button onClick={open}>New app</button> : null;
  };
  const { rerender } = render(<NewAppDialogProvider><Opener /></NewAppDialogProvider>);
  await userEvent.setup().click(screen.getByRole("button", { name: "New app" }));
  state.server = { id: "s1", disconnectedAt: LEFT() };
  rerender(<NewAppDialogProvider><Opener /></NewAppDialogProvider>);
  expect(screen.queryByRole("button", { name: "New app" })).not.toBeInTheDocument();
});
