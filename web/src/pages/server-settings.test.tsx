import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactElement, ReactNode } from "react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { apiBase } from "@/config";
import { fakeAPI } from "@/test/fake-api";
import { ServerAgentPage, ServerDockerPage, ServerDomainsPage, ServerGeneralPage, ServerRecoveryKeysPage, ServerStoragesPage } from "@/pages/server-settings";
import { connectInstance } from "@/test/instance";

type FakeServer = {
  id: string;
  name: string;
  lastSeenAt: string | null;
  disconnectedAt?: string;
  capabilities: Record<string, string>;
  features?: Record<string, boolean>;
};

const ALPHA: FakeServer = {
  id: "s1",
  name: "Alpha",
  lastSeenAt: "2026-10-13T09:00:00Z",
  capabilities: {
    server_ip: "203.0.113.7",
    system_cpu_cores: "4",
    system_memory_total: String(16 * 1024 ** 3),
    system_disk_total: String(512 * 1024 ** 3),
    version: "1.2.3",
  },
  features: { ingress: true },
};

const state = vi.hoisted(() => ({ server: null as FakeServer | null, online: true }));
// settings is what the page's one read of the settings answers.
const settings = vi.hoisted(() => ({
  answer: null as null | { settings: Record<string, unknown>; problems: unknown[] },
  error: null as string | null,
}));
const docker = vi.hoisted(() => ({ hasServer: true, updateAgent: vi.fn() }));
const mode = vi.hoisted(() => ({ standalone: false }));
const refresh = vi.hoisted(() => vi.fn());
const toastSuccess = vi.hoisted(() => vi.fn());
const toastError = vi.hoisted(() => vi.fn());

vi.mock("@/context/use-servers", () => ({
  useServers: () => ({
    activeServer: state.server,
    refresh,
    statusByServer: state.server && state.online ? { [state.server.id]: "online" } : {},
  }),
}));
vi.mock("@/config", async (orig) => ({
  ...(await orig<typeof import("@/config")>()),
  get isStandalone() {
    return mode.standalone;
  },
}));
vi.mock("@/context/use-docker", () => ({ useDocker: () => docker }));
vi.mock("sonner", () => ({ toast: { success: toastSuccess, error: toastError } }));
vi.mock("@/pages/settings-domains", () => ({
  DomainsSettings: (p: { top: ReactNode; listed: boolean }) => (
    <div>
      {p.top}
      <p>{p.listed ? "domains page with the list" : "domains page without the list"}</p>
    </div>
  ),
}));
vi.mock("@/hooks/use-server-settings", () => ({
  useServerSettings: () => ({ answer: settings.answer, error: settings.error, reload: vi.fn(), accept: vi.fn() }),
}));
vi.mock("@/pages/settings-storages", () => ({ StoragesSettings: () => <p>storages page</p> }));
vi.mock("@/pages/settings-docker", () => ({ DockerSettings: () => <p>docker page</p> }));
// The sections have their own tests; here each shows what it was given.
vi.mock("@/components/server-settings/commands-settings", () => ({
  CommandsSettings: (p: { serverId: string; online: boolean; canSave: boolean }) => (
    <p>{`commands settings of ${p.serverId}: ${p.online ? "online" : "offline"}, ${p.canSave ? "can save" : "read-only"}`}</p>
  ),
}));
const section = vi.hoisted(() => (name: string) => (p: { serverId: string; online: boolean; supported: boolean }) =>
  `${name} settings of ${p.serverId}: ${p.online ? "online" : "offline"}, ${p.supported ? "supported" : "older agent"}`,
);
vi.mock("@/components/server-settings/backups-settings", () => ({ BackupsSettings: (p: never) => <p>{section("backups")(p)}</p> }));
vi.mock("@/components/server-settings/monitoring-settings", () => ({
  MonitoringSettingsSection: (p: never) => <p>{section("monitoring")(p)}</p>,
}));
vi.mock("@/components/server-settings/ports-settings", () => ({ PortsSettings: (p: never) => <p>{section("ports")(p)}</p> }));
vi.mock("@/components/server-settings/ingress-settings", () => ({
  IngressSettingsSection: (p: never) => <p>{section("ingress")(p)}</p>,
}));

vi.mock("@/components/server-settings/recovery-keys", () => ({
  RecoveryKeysSettings: (p: { server: { id: string }; online: boolean }) => <p>{"recovery keys of " + p.server.id + ": " + (p.online ? "online" : "offline")}</p>,
  RecoveryKeyReminder: (p: { server: { id: string }; online: boolean }) => <p>{"key reminder of " + p.server.id + ": " + (p.online ? "online" : "offline")}</p>,
}));

function renderPage(page: ReactElement) {
  return render(
    <MemoryRouter initialEntries={["/server/s1/settings/x"]}>
      <Routes>
        <Route path="/server/s1/settings/x" element={page} />
        <Route path="/server/s1/settings/general" element={<p>general page</p>} />
        <Route path="/" element={<p>home page</p>} />
      </Routes>
    </MemoryRouter>,
  );
}

describe("server settings pages", () => {
  beforeEach(() => {
    state.server = ALPHA;
    state.online = true;
    settings.answer = null;
    settings.error = null;
    mode.standalone = false;
    refresh.mockReset();
    vi.unstubAllGlobals();
    docker.hasServer = true;
    docker.updateAgent.mockReset();
    toastSuccess.mockReset();
    toastError.mockReset();
  });

  it("shows the server's facts and status on General", () => {
    renderPage(<ServerGeneralPage />);
    expect(screen.getByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
    expect(screen.getByText("Alpha")).toBeInTheDocument();
    expect(screen.getByText("Online")).toBeInTheDocument();
    expect(screen.getByText("203.0.113.7")).toBeInTheDocument();
    expect(screen.getByText("4 cores")).toBeInTheDocument();
    expect(screen.getByText("16.0 GB")).toBeInTheDocument();
    expect(screen.getByText("512.0 GB")).toBeInTheDocument();
    // The disk is the data folder's filesystem, not necessarily the root disk.
    expect(screen.getByText("Disk (data folder)")).toBeInTheDocument();
    expect(screen.getByText("Size of the filesystem the agent keeps its data on.")).toBeInTheDocument();
    expect(screen.getByText("Running v1.2.3")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /See releases/ })).toHaveAttribute(
      "href",
      "https://github.com/dmtrkzntsv/winterflow/releases",
    );
    // The version field waits under Advanced, with what it does.
    expect(screen.queryByLabelText("Version")).not.toBeInTheDocument();
  });

  it("shows the Commands limits on the Agent page of a server whose agent runs commands, read-only while it is offline", () => {
    state.server = { ...ALPHA, features: { exec: true, settings: true } };
    const general = renderPage(<ServerGeneralPage />);
    expect(screen.queryByText(/commands settings of/)).not.toBeInTheDocument();
    general.unmount();
    const first = renderPage(<ServerAgentPage />);
    expect(screen.getByRole("heading", { level: 1, name: "Agent" })).toBeInTheDocument();
    expect(screen.getByText("commands settings of s1: online, can save")).toBeInTheDocument();
    first.unmount();
    state.online = false;
    state.server = { ...ALPHA, features: { exec: true } };
    renderPage(<ServerAgentPage />);
    expect(screen.getByText("commands settings of s1: offline, read-only")).toBeInTheDocument();
  });

  it("holds Backups, Monitoring and App ports on the Agent page", () => {
    state.server = { ...ALPHA, features: { settings_server: true } };
    const view = renderPage(<ServerAgentPage />);
    expect(screen.queryByText(/commands settings of/)).not.toBeInTheDocument();
    for (const name of ["backups", "monitoring", "ports"]) {
      expect(screen.getByText(`${name} settings of s1: online, supported`)).toBeInTheDocument();
    }
    view.unmount();
    state.online = false;
    state.server = { ...ALPHA, features: {} };
    renderPage(<ServerAgentPage />);
    expect(screen.getByText("backups settings of s1: offline, older agent")).toBeInTheDocument();
  });

  it("lists the file and env problems on top of the Agent page", () => {
    settings.answer = {
      settings: {},
      problems: [
        { id: "env.unused", section: "file", severity: "info", message: "INGRESS_ENABLED is still set but no longer used." },
        { id: "file.read", section: "file", severity: "error", message: "The settings file can't be used." },
        { id: "backups.cleanup", section: "backups", severity: "error", message: "Cleanup is paused." },
      ],
    };
    renderPage(<ServerAgentPage />);
    const list = screen.getByRole("list", { name: "Problems" });
    expect(within(list).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "The settings file can't be used.",
      "INGRESS_ENABLED is still set but no longer used.",
    ]);
  });

  it("says once on the Agent page that the settings couldn't be read", () => {
    state.server = { ...ALPHA, features: { exec: true, settings: true, settings_server: true } };
    settings.error = "not allowed";
    renderPage(<ServerAgentPage />);
    expect(screen.getAllByText(/Couldn't read the settings/)).toHaveLength(1);
    expect(screen.getByText("Couldn't read the settings: not allowed")).toBeInTheDocument();
    expect(screen.queryByText(/backups settings of/)).not.toBeInTheDocument();
  });

  it("says Offline once the agent is gone, and leaves out what it never reported", () => {
    state.online = false;
    state.server = { ...ALPHA, capabilities: {} };
    renderPage(<ServerGeneralPage />);
    expect(screen.getByText("Offline")).toBeInTheDocument();
    expect(screen.queryByText("IP address")).not.toBeInTheDocument();
    expect(screen.getByText("The agent hasn't reported its version yet.")).toBeInTheDocument();
  });

  it("updates the agent to a typed version", async () => {
    const user = userEvent.setup({ delay: null });
    docker.updateAgent.mockResolvedValue(undefined);
    renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByText("Installs a specific release from GitHub.")).toBeInTheDocument();
    const update = screen.getByRole("button", { name: "Update" });
    expect(update).toBeDisabled();
    await user.type(screen.getByLabelText("Version"), " 1.2.4 ");
    await user.click(update);
    expect(docker.updateAgent).toHaveBeenCalledWith("1.2.4");
    await waitFor(() =>
      expect(toastSuccess).toHaveBeenCalledWith("Update started", {
        description: "The agent restarts on the new version in a moment.",
      }),
    );
    expect(screen.getByLabelText("Version")).toHaveValue("");
  });

  it("keeps the version when the update is refused", async () => {
    const user = userEvent.setup({ delay: null });
    docker.updateAgent.mockRejectedValue(new Error("a restore is running"));
    renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    await user.type(screen.getByLabelText("Version"), "1.2.4");
    await user.click(screen.getByRole("button", { name: "Update" }));
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith("Couldn't update the agent", { description: "a restore is running" }),
    );
    expect(screen.getByLabelText("Version")).toHaveValue("1.2.4");
  });

  it("starts the update field over on another server", async () => {
    const user = userEvent.setup({ delay: null });
    const view = renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    await user.type(screen.getByLabelText("Version"), "1.2.4");
    state.server = { ...ALPHA, id: "s2", name: "Beta" };
    view.rerender(
      <MemoryRouter initialEntries={["/server/s1/settings/x"]}>
        <Routes>
          <Route path="/server/s1/settings/x" element={<ServerGeneralPage />} />
        </Routes>
      </MemoryRouter>,
    );
    // Another server's page starts folded and empty.
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByLabelText("Version")).toHaveValue("");
  });

  it("shows the ingress settings above the domains while ingress is on", () => {
    state.server = { ...ALPHA, features: { ingress: true, settings_server: true } };
    settings.answer = { settings: { ingress: { enabled: true } }, problems: [] };
    renderPage(<ServerDomainsPage />);
    expect(screen.getByText("ingress settings of s1: online, supported")).toBeInTheDocument();
    expect(screen.getByText("domains page with the list")).toBeInTheDocument();
  });

  it("keeps the domains listed while ingress is on but not running", () => {
    // The API derives the ingress feature from running.
    state.server = { ...ALPHA, features: { settings_server: true } };
    settings.answer = { settings: { ingress: { enabled: true } }, problems: [] };
    renderPage(<ServerDomainsPage />);
    expect(screen.getByText("domains page with the list")).toBeInTheDocument();
  });

  it("shows Domains without the list while ingress is off", () => {
    state.server = { ...ALPHA, features: { ingress: true, settings_server: true } };
    settings.answer = { settings: { ingress: { enabled: false } }, problems: [] };
    renderPage(<ServerDomainsPage />);
    expect(screen.getByText("ingress settings of s1: online, supported")).toBeInTheDocument();
    expect(screen.getByText("domains page without the list")).toBeInTheDocument();
  });

  it("lists an older agent's domains by its ingress feature", () => {
    settings.answer = { settings: {}, problems: [] };
    const view = renderPage(<ServerDomainsPage />);
    expect(screen.getByText("ingress settings of s1: online, older agent")).toBeInTheDocument();
    expect(screen.getByText("domains page with the list")).toBeInTheDocument();
    view.unmount();
    state.server = { ...ALPHA, features: {} };
    renderPage(<ServerDomainsPage />);
    expect(screen.getByText("domains page without the list")).toBeInTheDocument();
  });

  it("shows Storages", () => {
    renderPage(<ServerStoragesPage />);
    expect(screen.getByText("storages page")).toBeInTheDocument();
  });

  it("shows the Docker resources", () => {
    renderPage(<ServerDockerPage />);
    expect(screen.getByText("docker page")).toBeInTheDocument();
  });

  it("asks for a server when there is none", () => {
    docker.hasServer = false;
    state.server = null;
    renderPage(<ServerGeneralPage />);
    expect(screen.getByText("Select a server to manage its settings.")).toBeInTheDocument();
  });

  it("removes the server after a confirm, then reloads the list and leaves the page", async () => {
    const user = userEvent.setup({ delay: null });
    const api = fakeAPI({ "/api/v1/server/delete-server": {} });
    renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Remove server" }));
    const dialog = screen.getByRole("alertdialog", { name: "Remove Alpha?" });
    expect(dialog).toHaveTextContent("keep running on the machine");
    expect(dialog).toHaveTextContent("run the installer on it with --reenroll");
    expect(within(dialog).getByTestId("reenroll-command")).toHaveTextContent(
      `curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --url ${apiBase} --reenroll`,
    );
    expect(api.calls).toHaveLength(0);
    await user.click(within(dialog).getByRole("button", { name: "Remove server" }));
    await waitFor(() => expect(refresh).toHaveBeenCalled());
    expect(api.posted("/api/v1/server/delete-server")).toEqual([{ server_id: "s1" }]);
    expect(toastSuccess).toHaveBeenCalledWith("Removed Alpha");
    expect(await screen.findByText("home page")).toBeInTheDocument();
  });

  it("keeps the dialog open and says why when the removal is refused", async () => {
    const user = userEvent.setup({ delay: null });
    fakeAPI({ "/api/v1/server/delete-server": new Error("not allowed") });
    renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Remove server" }));
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Remove server" }));
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith("Couldn't remove the server", { description: "not allowed" }),
    );
    expect(refresh).not.toHaveBeenCalled();
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  });

  it("offers no removal on the standalone build", () => {
    mode.standalone = true;
    renderPage(<ServerGeneralPage />);
    expect(screen.queryByRole("button", { name: "Remove server" })).not.toBeInTheDocument();
  });
});

describe("a disconnected server's Overview", () => {
  beforeEach(() => {
    state.server = { ...ALPHA, disconnectedAt: "2027-01-01T10:00:00Z", features: { recovery_keys: true } };
    state.online = false;
    mode.standalone = false;
    refresh.mockReset();
  });

  it("says Disconnected, keeps the facts and offers only to remove it", () => {
    renderPage(<ServerGeneralPage />);
    expect(screen.getByText("Disconnected")).toBeInTheDocument();
    expect(screen.getByText("203.0.113.7")).toBeInTheDocument();
    expect(screen.queryByText("Offline")).not.toBeInTheDocument();
    expect(screen.queryByText(/key reminder/)).not.toBeInTheDocument();
    expect(screen.getAllByRole("button").map((b) => b.textContent)).toEqual(["Remove server"]);
  });

  it("removes it with its history, without a word on connecting it again", async () => {
    const user = userEvent.setup({ delay: null });
    const api = fakeAPI({ "/api/v1/server/delete-server": {} });
    renderPage(<ServerGeneralPage />);
    await user.click(screen.getByRole("button", { name: "Remove server" }));
    const dialog = screen.getByRole("alertdialog", { name: "Remove Alpha?" });
    expect(dialog).toHaveTextContent("history");
    expect(within(dialog).queryByTestId("reenroll-command")).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Remove server" }));
    await waitFor(() => expect(refresh).toHaveBeenCalled());
    expect(api.posted("/api/v1/server/delete-server")).toEqual([{ server_id: "s1" }]);
  });
});

describe("the server's Overview on a connected server", () => {
  it("shows the facts and the version, without an update or a removal", () => {
    state.server = ALPHA;
    state.online = true;
    connectInstance();
    renderPage(<ServerGeneralPage />);
    expect(screen.getByText("Alpha")).toBeInTheDocument();
    expect(screen.getByText(/Running v1\.2\.3/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Remove server|Advanced|Update/ })).not.toBeInTheDocument();
    expect(screen.getByText("Update the agent in Winterflow cloud.")).toBeInTheDocument();
  });

  it("is always online for its own settings", () => {
    state.server = { ...ALPHA, features: { settings_server: true } };
    state.online = false;
    connectInstance();
    renderPage(<ServerAgentPage />);
    expect(screen.getByText("backups settings of s1: online, supported")).toBeInTheDocument();
  });
});

describe("recovery keys", () => {
  beforeEach(() => {
    mode.standalone = false;
  });

  it("are on their own page, with a reminder on the Overview", () => {
    state.server = ALPHA;
    state.online = false;
    const page = renderPage(<ServerRecoveryKeysPage />);
    expect(screen.getByText("recovery keys of s1: offline")).toBeInTheDocument();
    page.unmount();
    renderPage(<ServerGeneralPage />);
    expect(screen.getByText("key reminder of s1: offline")).toBeInTheDocument();
  });

  it("are always within reach on the server's own UI", () => {
    state.server = ALPHA;
    state.online = false;
    connectInstance();
    renderPage(<ServerRecoveryKeysPage />);
    expect(screen.getByText("recovery keys of s1: online")).toBeInTheDocument();
  });
});
