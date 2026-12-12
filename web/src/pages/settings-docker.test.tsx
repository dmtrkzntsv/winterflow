import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { AppsContext, type AppsContextValue } from "@/context/apps-context-base";
import type { Docker } from "@/context/use-docker";
import { DockerSettings } from "@/pages/settings-docker";

vi.mock("@/context/use-servers", () => ({ useServers: () => ({ activeServerId: "srv-1" }) }));

const toastError = vi.hoisted(() => vi.fn());
const toastSuccess = vi.hoisted(() => vi.fn());
vi.mock("sonner", () => ({ toast: { success: toastSuccess, error: toastError } }));

const setupUser = () => userEvent.setup({ delay: null });

function fakeDocker(over: Partial<Docker> = {}): Docker {
  return {
    listRegistries: vi.fn().mockResolvedValue([{ address: "ghcr.io" }]),
    createRegistry: vi.fn().mockResolvedValue(undefined),
    deleteRegistry: vi.fn().mockResolvedValue(undefined),
    listNetworks: vi.fn().mockResolvedValue([
      { id: "n1", name: "bridge", driver: "bridge", scope: "local" },
      { id: "n2", name: "proxy", driver: "bridge", scope: "local" },
    ]),
    createNetwork: vi.fn().mockResolvedValue(undefined),
    deleteNetwork: vi.fn().mockResolvedValue(undefined),
    listVolumes: vi.fn().mockResolvedValue([]),
    createVolume: vi.fn().mockResolvedValue(undefined),
    deleteVolume: vi.fn().mockResolvedValue(undefined),
    ...over,
  } as unknown as Docker;
}

function renderPage(docker: Docker) {
  const apps = { apps: [] } as unknown as AppsContextValue;
  return render(
    <MemoryRouter>
      <AppsContext.Provider value={apps}>
        <DockerSettings docker={docker} />
      </AppsContext.Provider>
    </MemoryRouter>,
  );
}

describe("DockerSettings", () => {
  beforeEach(() => {
    toastError.mockReset();
    toastSuccess.mockReset();
  });

  it("puts registries, networks and volumes on one page", async () => {
    renderPage(fakeDocker());
    expect(screen.getByRole("heading", { level: 1, name: "Docker" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Registries" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Networks" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Volumes" })).toBeInTheDocument();
    expect(await screen.findByText("ghcr.io")).toBeInTheDocument();
    expect(await screen.findByText("proxy")).toBeInTheDocument();
    // Docker's own bridge waits behind the switch.
    expect(screen.getAllByText("bridge · local")).toHaveLength(1);
  });

  it("jumps to each section, with how many each lists", async () => {
    const docker = fakeDocker({
      listVolumes: vi.fn().mockResolvedValue([
        { name: "data", anonymous: false, in_use: true, orphan: false },
        { name: "0123abcd", anonymous: true, in_use: false, orphan: false },
      ]),
    });
    renderPage(docker);
    const nav = screen.getByRole("navigation", { name: "Sections" });
    // Built-in networks and anonymous volumes are left out of the counts.
    await waitFor(() => expect(nav).toHaveTextContent("Registries 1·Networks 1·Volumes 1"));
    expect(within(nav).getByRole("link", { name: "Networks 1" })).toHaveAttribute("href", "#docker-networks");
    const scroll = vi.fn();
    const target = document.getElementById("docker-volumes")!;
    target.scrollIntoView = scroll;
    await setupUser().click(within(nav).getByRole("link", { name: "Volumes 1" }));
    expect(scroll).toHaveBeenCalled();
    expect(target).toHaveFocus();
    expect(within(target).getByRole("region", { name: "Volumes" })).toBeInTheDocument();
  });

  it("puts app networks first, folds the rest under Other networks, the built-in ones behind a switch, and names them in full on hover", async () => {
    const user = setupUser();
    const docker = fakeDocker({
      listNetworks: vi.fn().mockResolvedValue([
        { id: "n1", name: "bridge", driver: "bridge", scope: "local" },
        { id: "n2", name: "wf-a1_default", driver: "bridge", scope: "local" },
        { id: "n3", name: "proxy", driver: "bridge", scope: "local" },
      ]),
    });
    const apps = { apps: [{ id: "a1", name: "Notes" }] } as unknown as AppsContextValue;
    render(
      <MemoryRouter>
        <AppsContext.Provider value={apps}>
          <DockerSettings docker={docker} />
        </AppsContext.Provider>
      </MemoryRouter>,
    );
    const section = screen.getByRole("region", { name: "Networks" });
    const notes = await within(section).findByRole("list", { name: "Notes" });
    expect(within(notes).getByText("default")).toHaveAttribute("title", "wf-a1_default · id n2");
    // With an app's networks listed, the rest wait behind the disclosure.
    expect(within(section).queryByRole("list", { name: "Other" })).not.toBeInTheDocument();
    await user.click(within(section).getByRole("button", { name: "Other networks (1)" }));
    expect(within(within(section).getByRole("list", { name: "Other" })).getByRole("button", { name: "Remove network proxy" })).toBeInTheDocument();
    // A leftover app network can be removed, after a confirmation that says
    // a deploy that still uses it creates it again.
    await user.click(within(notes).getByRole("button", { name: "Remove network wf-a1_default" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(confirm).toHaveTextContent("If the app still uses it, its next deploy creates it again.");
    await user.click(within(confirm).getByRole("button", { name: "Remove network" }));
    await waitFor(() => expect(docker.deleteNetwork).toHaveBeenCalledWith("wf-a1_default"));
    expect(within(section).queryByText("bridge", { selector: "span.font-mono" })).not.toBeInTheDocument();
    await user.click(within(section).getByRole("switch", { name: "Show 1 built-in" }));
    const builtin = within(section).getByRole("list", { name: "Built-in" });
    expect(builtin).toHaveTextContent("bridge");
    expect(within(builtin).queryByRole("button")).not.toBeInTheDocument();
  });

  it("removes a registry only after a confirmation", async () => {
    const user = setupUser();
    const docker = fakeDocker();
    renderPage(docker);
    await user.click(await screen.findByRole("button", { name: "Remove registry ghcr.io" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(docker.deleteRegistry).not.toHaveBeenCalled();
    await user.click(within(confirm).getByRole("button", { name: "Remove registry" }));
    expect(docker.deleteRegistry).toHaveBeenCalledWith("ghcr.io");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(toastSuccess).toHaveBeenCalledWith("Registry removed");
    expect(docker.listRegistries).toHaveBeenCalledTimes(2);
  });

  it("returns focus to Add registry after a removal, and to the opener when it fails", async () => {
    const user = setupUser();
    const docker = fakeDocker({
      listRegistries: vi.fn().mockResolvedValueOnce([{ address: "ghcr.io" }, { address: "quay.io" }]).mockResolvedValue([{ address: "quay.io" }]),
      deleteRegistry: vi.fn().mockRejectedValueOnce(new Error("busy")).mockResolvedValue(undefined),
    });
    renderPage(docker);
    const opener = await screen.findByRole("button", { name: "Remove registry ghcr.io" });
    await user.click(opener);
    let confirm = await screen.findByRole("alertdialog");
    await user.click(within(confirm).getByRole("button", { name: "Remove registry" }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    await user.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(opener).toHaveFocus());

    await user.click(opener);
    confirm = await screen.findByRole("alertdialog");
    await user.click(within(confirm).getByRole("button", { name: "Remove registry" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Remove registry ghcr.io" })).not.toBeInTheDocument());
    await waitFor(() => expect(screen.getByRole("button", { name: /Add registry/ })).toHaveFocus());
  });

  it("keeps a removal's title while its confirmation closes", async () => {
    const user = setupUser();
    renderPage(fakeDocker());
    await user.click(await screen.findByRole("button", { name: "Remove registry ghcr.io" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText("Remove ghcr.io?")).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: "Cancel" }));
    expect(within(confirm).queryByText("Remove this registry?")).not.toBeInTheDocument();
  });

  it("offers no removal of a built-in network and keeps the confirmation open when a removal fails", async () => {
    const user = setupUser();
    const docker = fakeDocker({
      deleteNetwork: vi.fn().mockRejectedValue(new Error("network proxy has active endpoints")),
    });
    renderPage(docker);
    await screen.findByText("proxy");
    expect(screen.queryByRole("button", { name: "Remove network bridge" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Remove network proxy" }));
    const confirm = await screen.findByRole("alertdialog");
    await user.click(within(confirm).getByRole("button", { name: "Remove network" }));
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith("Couldn't remove the network", {
        description: "network proxy has active endpoints",
      }),
    );
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
    expect(screen.getByText("proxy")).toBeInTheDocument();
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Remove network proxy" })).toHaveFocus());
  });

  it("returns focus to Add network after a network is removed", async () => {
    const user = setupUser();
    const docker = fakeDocker({
      listNetworks: vi
        .fn()
        .mockResolvedValueOnce([{ id: "n2", name: "proxy", driver: "bridge", scope: "local" }])
        .mockResolvedValue([]),
    });
    renderPage(docker);
    await user.click(await screen.findByRole("button", { name: "Remove network proxy" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Remove network" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    await waitFor(() => expect(screen.getByRole("button", { name: /Add network/ })).toHaveFocus());
  });

  it("adds a registry, wiping the password when the dialog closes", async () => {
    const user = setupUser();
    const docker = fakeDocker();
    renderPage(docker);
    await user.click(screen.getByRole("button", { name: /Add registry/ }));
    let dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Address"), "registry.example.com");
    await user.type(within(dialog).getByLabelText("Username"), "bot");
    await user.type(within(dialog).getByLabelText("Password"), "SECRET");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    await user.click(screen.getByRole("button", { name: /Add registry/ }));
    dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByLabelText("Password")).toHaveValue("");
    const add = within(dialog).getByRole("button", { name: "Add" });
    expect(add).toBeDisabled();
    await user.type(within(dialog).getByLabelText("Address"), "registry.example.com");
    await user.type(within(dialog).getByLabelText("Username"), "bot");
    await user.type(within(dialog).getByLabelText("Password"), "pw");
    await user.click(add);
    expect(docker.createRegistry).toHaveBeenCalledWith("registry.example.com", "bot", "pw");
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("creates a network", async () => {
    const user = setupUser();
    const docker = fakeDocker();
    renderPage(docker);
    await user.click(screen.getByRole("button", { name: /Add network/ }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Name"), " web ");
    await user.click(within(dialog).getByRole("button", { name: "Create" }));
    expect(docker.createNetwork).toHaveBeenCalledWith("web");
    await waitFor(() => expect(docker.listNetworks).toHaveBeenCalledTimes(2));
  });

  it("opens Other networks after a create, so the new network is in sight", async () => {
    const user = setupUser();
    const listNetworks = vi
      .fn()
      .mockResolvedValueOnce([{ id: "n2", name: "wf-a1_default", driver: "bridge", scope: "local" }])
      .mockResolvedValue([
        { id: "n2", name: "wf-a1_default", driver: "bridge", scope: "local" },
        { id: "n3", name: "web", driver: "bridge", scope: "local" },
      ]);
    const apps = { apps: [{ id: "a1", name: "Notes" }] } as unknown as AppsContextValue;
    render(
      <MemoryRouter>
        <AppsContext.Provider value={apps}>
          <DockerSettings docker={fakeDocker({ listNetworks })} />
        </AppsContext.Provider>
      </MemoryRouter>,
    );
    const section = screen.getByRole("region", { name: "Networks" });
    await within(section).findByRole("list", { name: "Notes" });
    await user.click(within(section).getByRole("button", { name: /Add network/ }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Name"), "web");
    await user.click(within(dialog).getByRole("button", { name: "Create" }));
    const other = await within(section).findByRole("list", { name: "Other" });
    expect(other).toHaveTextContent("web");
  });

  it("says No networks yet with only Docker's built-in ones, until they're shown", async () => {
    const user = setupUser();
    renderPage(fakeDocker({ listNetworks: vi.fn().mockResolvedValue([{ id: "n1", name: "bridge", driver: "bridge", scope: "local" }]) }));
    expect(await screen.findByText("No networks yet.")).toBeInTheDocument();
    await user.click(screen.getByRole("switch", { name: "Show 1 built-in" }));
    expect(screen.getByRole("list", { name: "Built-in" })).toHaveTextContent("bridge");
    expect(screen.queryByText("No networks yet.")).not.toBeInTheDocument();
  });

  it("says so when a list is empty or can't be loaded", async () => {
    const user = setupUser();
    const listNetworks = vi.fn().mockRejectedValueOnce(new Error("agent offline")).mockResolvedValue([]);
    renderPage(fakeDocker({ listRegistries: vi.fn().mockResolvedValue([]), listNetworks }));
    expect(await screen.findByText("No registries. Add one to pull private images.")).toBeInTheDocument();
    expect(await screen.findByText("Couldn't load networks.")).toBeInTheDocument();
    expect(toastError).toHaveBeenCalledWith("Couldn't load networks", { description: "agent offline" });
    await user.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("No networks yet.")).toBeInTheDocument();
  });
});
