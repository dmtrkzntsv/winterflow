import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ProfileContext, type ProfileContextValue } from "@/context/profile-context-base";
import OrgMembersPage from "@/pages/org-members";
import { fakeAPI } from "@/test/fake-api";
import { WaitTimeoutError } from "@/context/notifications-context-base";
import { ServersContext, type ServersContextValue } from "@/context/servers-context-base";
import { fakeAgent, recoveryKey } from "@/test/recovery-keys";

const { toastError, toastWarning } = vi.hoisted(() => ({ toastError: vi.fn(), toastWarning: vi.fn() }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: toastError, warning: toastWarning } }));

const ME = {
  id: "u-me",
  name: "Ann Lee",
  email: "ann@example.test",
  provider: "local",
  last_seen_at: "2026-10-10T12:00:00Z",
  created_at: "2026-10-01T12:00:00Z",
};
const BOB = { ...ME, id: "u-bob", name: "Bob", email: "bob@example.test" };

function routes(over: Record<string, unknown> = {}) {
  return fakeAPI({
    "/api/v1/org/get-members": [ME, BOB],
    "/api/v1/org/get-organization": { org_id: "o-1", name: "Homelab", icon: "", color: "#64748b" },
    "/api/v1/org/create-user": { user_id: "u-new", email: "cy@example.test", temp_password: "TEMP-PASS-123456" },
    "/api/v1/org/reset-member-password": { temp_password: "RESET-PASS-1" },
    "/api/v1/org/remove-member": null,
    "/api/v1/org/update-organization": null,
    ...over,
  });
}

function renderPage(section: "organization" | "members") {
  const profile = {
    profile: { user_id: ME.id, name: ME.name, email: ME.email, must_change_password: false },
  } as ProfileContextValue;
  return render(
    <ProfileContext.Provider value={profile}>
      <OrgMembersPage section={section} />
    </ProfileContext.Provider>,
  );
}

const setupUser = () => userEvent.setup({ delay: null });

describe("OrgMembersPage", () => {
  beforeEach(() => {
    toastError.mockReset();
    vi.spyOn(window, "confirm");
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("edits the organization's name, icon and colour in place, without its id", async () => {
    const user = setupUser();
    const api = routes();
    renderPage("organization");
    expect(screen.getByRole("heading", { level: 1, name: "Organization" })).toBeInTheDocument();
    const name = await screen.findByLabelText("Name");
    expect(name).toHaveValue("Homelab");
    expect(screen.queryByText("o-1")).not.toBeInTheDocument();
    // The Icon label stacks above its button, like Name and Colour.
    expect(screen.getByTestId("org-icon-field").className).toContain("grid");
    // The row aligns at the top, so Icon, Name and Colour labels share a line.
    expect(screen.getByTestId("org-look-row")).toHaveClass("items-start");
    const save = screen.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    await user.clear(name);
    expect(screen.getByRole("alert")).toHaveTextContent("Give the organization a name.");
    await user.type(name, "Lab");
    await user.click(save);
    expect(api.posted("/api/v1/org/update-organization")).toEqual([{ name: "Lab", icon: "", color: "#64748b" }]);
    expect(screen.queryByRole("button", { name: /Add member/ })).not.toBeInTheDocument();
  });

  it("lists members as rows, you included, with a menu for everyone else", async () => {
    routes();
    renderPage("members");
    expect(screen.getByRole("heading", { level: 1, name: "Members" })).toBeInTheDocument();
    expect(await screen.findByText("Bob")).toBeInTheDocument();
    expect(screen.getByText("(you)")).toBeInTheDocument();
    expect(screen.getByText("AL")).toBeInTheDocument();
    expect(screen.getByText("bob@example.test")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Actions for Bob" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Actions for Ann Lee" })).not.toBeInTheDocument();
    expect(screen.queryByRole("columnheader")).not.toBeInTheDocument();
  });

  it("adds a member and hands over the temporary password", async () => {
    const user = setupUser();
    const api = routes();
    renderPage("members");
    await user.click(await screen.findByRole("button", { name: /Add member/ }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent("Enter a name and an email.");
    await user.type(within(dialog).getByLabelText("Name"), "Cy");
    await user.type(within(dialog).getByLabelText("Email"), "cy@example.test");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await screen.findByText("Member added")).toBeInTheDocument();
    expect(screen.getByLabelText("Temporary password")).toHaveValue("TEMP-PASS-123456");
    expect(screen.getByRole("button", { name: "Copy temporary password" })).toBeInTheDocument();
    expect(api.posted("/api/v1/org/create-user")).toEqual([{ name: "Cy", email: "cy@example.test" }]);
  });

  it("removes a member after a confirmation, never window.confirm", async () => {
    const user = setupUser();
    const api = routes();
    renderPage("members");
    await user.click(await screen.findByRole("button", { name: "Actions for Bob" }));
    await user.click(await screen.findByRole("menuitem", { name: "Remove" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(confirm).toHaveTextContent("Remove Bob?");
    await user.click(within(confirm).getByRole("button", { name: "Remove member" }));
    await waitFor(() => expect(api.posted("/api/v1/org/remove-member")).toEqual([{ user_id: "u-bob" }]));
    expect(window.confirm).not.toHaveBeenCalled();
    // Bob's row (and its menu) is gone: focus lands on Add member, not <body>.
    await waitFor(() => expect(screen.getByRole("button", { name: /Add member/ })).toHaveFocus());
  });

  it("keeps the confirmation when a removal is refused", async () => {
    const user = setupUser();
    routes({ "/api/v1/org/remove-member": new Error("cannot remove the last member") });
    renderPage("members");
    await user.click(await screen.findByRole("button", { name: "Actions for Bob" }));
    await user.click(await screen.findByRole("menuitem", { name: "Remove" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Remove member" }));
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith("Couldn't remove the member", { description: "cannot remove the last member" }),
    );
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
    expect(screen.getByText("Bob")).toBeInTheDocument();
    // The confirmation stays open and keeps focus inside it; cancelling returns to the opener.
    await user.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Actions for Bob" })).toHaveFocus());
  });

  it("resets a password after a confirmation and shows the new one once", async () => {
    const user = setupUser();
    const api = routes();
    renderPage("members");
    await user.click(await screen.findByRole("button", { name: "Actions for Bob" }));
    await user.click(await screen.findByRole("menuitem", { name: "Reset password" }));
    const confirm = await screen.findByRole("alertdialog");
    await user.click(within(confirm).getByRole("button", { name: "Reset password" }));
    expect(await screen.findByText("Password reset")).toBeInTheDocument();
    expect(screen.getByLabelText("Temporary password")).toHaveValue("RESET-PASS-1");
    expect(api.posted("/api/v1/org/reset-member-password")).toEqual([{ user_id: "u-bob" }]);
  });
});

describe("removing a member who made recovery keys", () => {
  // Another account with Bob's address, as a provider can bring one.
  const CARL = { ...BOB, id: "u-carl", name: "Carl", provider: "cloudflare" };
  const bobs = (id: string) => recoveryKey({ id, made_by: BOB.email, made_by_id: BOB.id });
  const server = (id: string, name: string, features: Record<string, boolean> = { recovery_keys: true }) => ({ id, name, features });
  const SERVERS = [
    server("s1", "homelab"),
    server("s2", "attic"),
    server("s3", "garage"),
    server("s4", "cloudless", {}),
    // It left the cloud: nobody can ask it, and it isn't offline either.
    { ...server("s5", "gone"), disconnectedAt: "2027-01-01T10:00:00Z" },
  ];
  const DELETE = "/api/v1/server/delete-recovery-key";

  function renderMembers(agent: ReturnType<typeof fakeAgent>, online = ["s1", "s2", "s4"]) {
    const servers = { servers: SERVERS, statusByServer: Object.fromEntries(online.map((id) => [id, "online"])) } as unknown as ServersContextValue;
    const profile = { profile: { user_id: ME.id, name: ME.name, email: ME.email, must_change_password: false } } as ProfileContextValue;
    render(
      <ProfileContext.Provider value={profile}>
        <ServersContext.Provider value={servers}>
          <agent.Provider>
            <OrgMembersPage section="members" />
          </agent.Provider>
        </ServersContext.Provider>
      </ProfileContext.Provider>,
    );
  }
  const routesFor = (over: Record<string, unknown> = {}) => ({
    "/api/v1/org/get-members": [ME, BOB, CARL],
    "/api/v1/org/remove-member": null,
    ...over,
  });
  const ask = async (user: ReturnType<typeof setupUser>, name: string) => {
    await user.click(await screen.findByRole("button", { name: `Actions for ${name}` }));
    await user.click(await screen.findByRole("menuitem", { name: "Remove" }));
    return screen.findByRole("alertdialog");
  };
  const READ = "/api/v1/server/get-recovery-keys";
  const reads = (agent: ReturnType<typeof fakeAgent>) => agent.calls.filter((c) => c.path === READ).length;
  const confirm = async (user: ReturnType<typeof setupUser>, dialog: HTMLElement) => {
    await user.click(within(dialog).getByRole("button", { name: "Remove member" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
  };
  // The warning stays until it is closed.
  const warned = (description: string) =>
    expect(toastWarning).toHaveBeenCalledWith("Bob may still have recovery keys that sign in", { description, duration: Infinity, closeButton: true });
  beforeEach(() => {
    toastError.mockReset();
    toastWarning.mockReset();
  });
  afterEach(() => vi.unstubAllGlobals());

  it("offers to delete the member's keys, and not those of somebody with the same address", async () => {
    const user = setupUser();
    const agent = fakeAgent({
      keys: {
        s1: [bobs("k1"), recoveryKey({ id: "k2", made_by: BOB.email, made_by_id: CARL.id })],
        s2: [recoveryKey({ id: "k3", made_by: "old@example.test", made_by_id: BOB.id }), recoveryKey({ id: "k4", made_by: BOB.id, made_by_id: "" })],
      },
      routes: routesFor(),
    });
    renderMembers(agent, ["s1", "s2", "s3"]);
    const dialog = await ask(user, "Bob");
    expect(await within(dialog).findByRole("checkbox", { name: "Also delete the 2 recovery keys they made (on homelab and attic)" })).toBeChecked();
    expect(within(dialog).getAllByRole("checkbox")).toHaveLength(1);
    expect(dialog).not.toHaveTextContent("offline");
    expect(dialog).not.toHaveTextContent("cloudless");
    expect(dialog).not.toHaveTextContent("gone");
    await confirm(user, dialog);
    expect(agent.posted(DELETE)).toEqual([{ server_id: "s1", id: "k1" }, { server_id: "s2", id: "k3" }]);
    // The member goes first: a refused removal deletes nothing.
    const paths = agent.calls.map((c) => c.path);
    expect(paths.indexOf("/api/v1/org/remove-member")).toBeLessThan(paths.indexOf(DELETE));
    expect(toastWarning).not.toHaveBeenCalled();
  });

  it("deletes a key that was made after the dialog opened, and one made while it deletes", async () => {
    const user = setupUser();
    const agent = fakeAgent({
      keys: { s1: [] },
      remove: ({ id }) => {
        if (id === "late") agent.keys.s2 = [bobs("later")];
        return {};
      },
      routes: routesFor(),
    });
    renderMembers(agent, ["s1", "s2", "s3"]);
    const dialog = await ask(user, "Bob");
    expect(await within(dialog).findByRole("checkbox", { name: "Also delete the recovery keys they made (none found yet)" })).toBeChecked();
    agent.keys.s1 = [bobs("late")];
    await confirm(user, dialog);
    expect(agent.posted(DELETE)).toEqual([{ server_id: "s1", id: "late" }, { server_id: "s2", id: "later" }]);
    // At the opening, then until a round found nothing.
    expect(reads(agent)).toBe(3 * 4);
    expect(toastWarning).not.toHaveBeenCalled();
  });

  it("looks three times at most", async () => {
    const user = setupUser();
    let n = 0;
    const agent = fakeAgent({
      keys: { s1: [bobs("k0")] },
      remove: () => {
        agent.keys.s2 = [bobs(`k${++n}`)];
        return {};
      },
      routes: routesFor(),
    });
    renderMembers(agent, ["s1", "s2", "s3"]);
    await confirm(user, await ask(user, "Bob"));
    expect(agent.posted(DELETE)).toHaveLength(3);
    // They went, but whoever made them may have made another since.
    warned("New recovery keys were still being made on attic. Look for their keys on its Recovery keys page.");
  });

  it("names an offline server before the removal and, until it is closed, after it", async () => {
    const user = setupUser();
    const agent = fakeAgent({ keys: { s1: [bobs("k1")], s3: [bobs("k9")] }, routes: routesFor() });
    renderMembers(agent);
    const dialog = await ask(user, "Bob");
    expect(dialog).toHaveTextContent("garage is offline, so keys made there can't be deleted now. Delete them on its Recovery keys page once it is back.");
    await confirm(user, dialog);
    expect(agent.posted(DELETE)).toEqual([{ server_id: "s1", id: "k1" }]);
    warned("garage is offline. Look for their keys on its Recovery keys page.");
  });

  it("reads and deletes nothing when asked to keep the keys, nor when the removal is refused", async () => {
    const user = setupUser();
    let refuse = true;
    const agent = fakeAgent({
      keys: { s1: [bobs("k1")] },
      routes: routesFor({ "/api/v1/org/remove-member": () => (refuse ? new Error("no") : null) }),
    });
    renderMembers(agent);
    const dialog = await ask(user, "Bob");
    const box = await within(dialog).findByRole("checkbox", { name: "Also delete the recovery key they made (on homelab)" });
    const before = reads(agent);
    await user.click(within(dialog).getByRole("button", { name: "Remove member" }));
    await waitFor(() => expect(toastError).toHaveBeenCalled());
    expect(reads(agent)).toBe(before);
    refuse = false;
    await user.click(box);
    await confirm(user, dialog);
    expect(reads(agent)).toBe(before);
    expect(agent.posted(DELETE)).toEqual([]);
    expect(toastWarning).not.toHaveBeenCalled();
  });

  it("says which server kept a key", async () => {
    const user = setupUser();
    const agent = fakeAgent({
      keys: { s1: [bobs("k1")] },
      remove: () => ({ status: 1, error: "The recovery keys are in use. Try again in a moment." }),
      routes: routesFor(),
    });
    renderMembers(agent, ["s1", "s2", "s3"]);
    await confirm(user, await ask(user, "Bob"));
    warned("homelab: The recovery keys are in use. Try again in a moment. Look for their keys on its Recovery keys page.");
    expect(screen.queryByText("Bob")).not.toBeInTheDocument();
  });

  it("names a server whose keys couldn't be read", async () => {
    const user = setupUser();
    renderMembers(fakeAgent({ keys: { s1: new WaitTimeoutError() }, routes: routesFor() }));
    const dialog = await ask(user, "Bob");
    expect(await within(dialog).findByText("The recovery keys on homelab couldn't be read. Check its Recovery keys page for keys they made.")).toBeInTheDocument();
    await confirm(user, dialog);
    warned("garage is offline. The recovery keys on homelab couldn't be read. Look for their keys on the Recovery keys pages of garage and homelab.");
  });
});
