import { useState } from "react";
import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { AppEditor } from "@/components/app-editor";
import { NotificationsContext } from "@/context/notifications-context-base";
import { emptyEditorState, newGitSource } from "@/lib/app-editor-io";
import type { FieldErrors } from "@/lib/field-errors";
import { connection, notConnected, publications } from "@/test/cloudflare";
import { fakeAPI } from "@/test/fake-api";
import { flushPending } from "@/test/flush";
import { quietNotifications } from "@/test/notifications";
import type { AppEditorState } from "@/types/app-config";

let servers: { activeServer: { id: string; features?: Record<string, boolean> } | null; loading: boolean };
vi.mock("@/context/use-servers", () => ({ useServers: () => servers }));
vi.mock("@/hooks/use-shared-names", () => ({ useSharedNames: () => [] }));
vi.mock("@/components/code-editor", () => ({ CodeEditor: () => <textarea aria-label="code" /> }));
vi.mock("@/components/image-tag-picker", () => ({
  ImageTagPicker: ({ image }: { image: string }) => <button>tags of {image}</button>,
}));

function Harness({ initial, errors, refused }: { initial: AppEditorState; errors?: FieldErrors; refused?: number }) {
  const [state, setState] = useState(initial);
  return (
    <MemoryRouter>
      <AppEditor state={state} onChange={setState} errors={errors} refused={refused} />
      <output aria-label="state">{JSON.stringify(state.config)}</output>
    </MemoryRouter>
  );
}
const config = () => JSON.parse(screen.getByRole("status", { name: "state" }).textContent ?? "{}");

beforeEach(() => {
  servers = { activeServer: null, loading: true };
});
afterEach(() => vi.unstubAllGlobals());

const PROXY = { activeServer: { id: "s1", features: { ingress: true } }, loading: false };
const DOMAINS_API = {
  "/api/v1/domain/get-domains": { domains: [] },
  "/api/v1/domains/check": { available: true, covered: true, registration: null, claims: null },
};
const redirectState = (): AppEditorState => {
  const s = emptyEditorState();
  return {
    ...s,
    config: {
      ...s.config,
      ingress: {
        domains: [{ id: "d1", domain: "", upstream_port: "", ssl: true }],
        redirects: [{ id: "r1", domain: "old.example.com", path: "", to: "nope", code: 301, ssl: true }],
      },
    },
  };
};
const REDIRECT_ERR = { "redirect-to:r1": "Send it to a full address starting with http:// or https://." };

describe("AppEditor storage variables", () => {
  it("lists the referenced storage variables read-only, secrets masked", () => {
    const state: AppEditorState = {
      ...emptyEditorState(),
      storageVariables: [
        { name: "WF_STORAGE_HETZNER_BUCKET", storage: "hetzner", secret: false },
        { name: "WF_STORAGE_HETZNER_SECRET_ACCESS_KEY", storage: "hetzner", secret: true },
      ],
    };
    render(<Harness initial={state} />);
    const rows = within(screen.getByRole("list", { name: "Storage variables" })).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("WF_STORAGE_HETZNER_BUCKET");
    expect(rows[0]).toHaveTextContent("provided by storage hetzner");
    expect(rows[0]).not.toHaveTextContent("Secret");
    expect(rows[1]).toHaveTextContent("Secret");
    expect(screen.queryByText(/<encrypted>/)).not.toBeInTheDocument();
    expect(within(rows[0]).queryByRole("textbox")).not.toBeInTheDocument();
    expect(screen.queryByText("No variables yet.")).not.toBeInTheDocument();
  });

  it("keeps the empty state without any variable", () => {
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.getByText("No variables yet.")).toBeInTheDocument();
    expect(screen.queryByRole("list", { name: "Storage variables" })).not.toBeInTheDocument();
  });
});

describe("AppEditor declared variables", () => {
  it("shows the declared variables' form first and lists only the others below", () => {
    const s = emptyEditorState();
    const state: AppEditorState = {
      ...s,
      declared: [{ name: "BASE_URL", required: true, encrypted: false, default: null, services: ["app"] }],
      config: {
        ...s.config,
        variables: [
          { id: "a", name: "BASE_URL", is_encrypted: false },
          { id: "b", name: "EXTRA", is_encrypted: false },
        ],
      },
      variables: { a: "https://x", b: "1" },
      declaredRows: { BASE_URL: "a" },
    };
    render(<Harness initial={state} />);
    expect(screen.getByRole("group", { name: "Declared variables" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Other variables" })).toBeInTheDocument();
    const names = screen.getAllByRole("textbox", { name: "Variable name" }).map((el) => (el as HTMLInputElement).value);
    expect(names).toEqual(["EXTRA"]);
  });

  it("keeps a free-form row whose name is typed to match a declared one, focused", async () => {
    const user = userEvent.setup();
    const s = emptyEditorState();
    const state: AppEditorState = {
      ...s,
      declared: [{ name: "BASE_URL", required: false, encrypted: false, default: null, services: ["app"] }],
      config: { ...s.config, variables: [{ id: "b", name: "", is_encrypted: false }] },
      variables: { b: "" },
      declaredRows: {},
    };
    render(<Harness initial={state} />);
    const name = screen.getByRole("textbox", { name: "Variable name" });
    await user.type(name, "BASE_URL");
    expect(name).toBeInTheDocument();
    expect(name).toHaveFocus();
    expect(name).toHaveValue("BASE_URL");
  });
});

describe("AppEditor ports", () => {
  it("shows the Ports section only for an app with expose entries", () => {
    servers = { activeServer: { id: "s1", features: {} }, loading: false };
    const state: AppEditorState = {
      ...emptyEditorState(),
      expose: [{ id: "app:8080/http", container: "app", port: 8080, protocol: "http", host_port: 20013, bind: "127.0.0.1", pinned: false }],
    };
    const { unmount } = render(<Harness initial={state} />);
    expect(screen.getByRole("heading", { name: "Ports" })).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Ports" })).toHaveTextContent("port 20013");
    unmount();
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.queryByRole("heading", { name: "Ports" })).not.toBeInTheDocument();
  });
});

describe("AppEditor", () => {
  it("shows only what runs: no name, icon, colour or description", () => {
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.getByRole("heading", { name: "Files" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Variables" })).toBeInTheDocument();
    expect(screen.queryByLabelText("Name")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Description")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Color")).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Details" })).not.toBeInTheDocument();
  });

  it("edits files through the shared files section", async () => {
    const user = userEvent.setup();
    render(<Harness initial={emptyEditorState()} />);
    await user.click(screen.getAllByRole("button", { name: /Add file/ })[0]);
    expect(config().files).toHaveLength(2);
  });

  it("keeps Deploy from Git closed until used, and opens it as the Git source", async () => {
    const user = userEvent.setup();
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.queryByRole("switch", { name: "Deploy from Git" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Deploy from Git" }));
    await user.click(screen.getByRole("switch", { name: "Deploy from Git" }));
    expect(screen.getByRole("heading", { name: "Git source" })).toBeInTheDocument();
    expect(screen.getByLabelText("Repository URL")).toBeInTheDocument();
    expect(config().source).toEqual(newGitSource());
  });

  it("keeps keyboard focus on Deploy from Git when it is switched on and off", async () => {
    const user = userEvent.setup();
    render(<Harness initial={emptyEditorState()} />);
    await user.click(screen.getByRole("button", { name: "Deploy from Git" }));
    screen.getByRole("switch", { name: "Deploy from Git" }).focus();
    await user.keyboard(" ");
    expect(screen.getByRole("heading", { name: "Git source" })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Deploy from Git" })).toHaveFocus();
    await user.keyboard(" ");
    expect(config().source).toBeUndefined();
    // Off again: the closed disclosure's button has it, not the page.
    expect(screen.getByRole("button", { name: "Deploy from Git" })).toHaveFocus();
  });

  it("shows an app's Git source up front, and says the repository's compose file runs", () => {
    const s = emptyEditorState();
    render(
      <Harness
        initial={{
          ...s,
          config: { ...s.config, files: [], source: { ...newGitSource(), repo_url: "https://x.test/r" } },
          files: {},
        }}
      />,
    );
    expect(screen.getByLabelText("Repository URL")).toHaveValue("https://x.test/r");
    expect(screen.getByRole("switch", { name: "Deploy from Git" })).toBeChecked();
    expect(screen.getByText(/The repository's compose file runs/)).toBeInTheDocument();
    expect(screen.queryByText(/Add at least a/)).not.toBeInTheDocument();
  });

  it("keeps image versions under Advanced", async () => {
    const user = userEvent.setup();
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.queryByRole("button", { name: "tags of nginx:alpine" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByRole("heading", { name: /Image versions in/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "tags of nginx:alpine" })).toBeInTheDocument();
  });

  it("has no Domains section without the built-in proxy, only one quiet line", () => {
    servers = { activeServer: { id: "s1", features: {} }, loading: false };
    render(<Harness initial={emptyEditorState()} />);
    expect(screen.queryByRole("heading", { name: "Domains" })).not.toBeInTheDocument();
    expect(screen.getByText("People reach the app on the port its compose file publishes.")).toBeInTheDocument();
    expect(screen.queryByLabelText("Hostname")).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Addresses" })).not.toBeInTheDocument();
  });

  it("puts addresses under Domains and redirects under Advanced, each with its sub-heading", async () => {
    const user = userEvent.setup();
    servers = PROXY;
    fakeAPI(DOMAINS_API);
    render(<Harness initial={redirectState()} />);
    expect(screen.getByRole("heading", { name: "Addresses" })).toBeInTheDocument();
    expect(screen.getByLabelText("Hostname")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Redirects" })).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Redirect to")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByRole("heading", { name: "Redirects" })).toBeInTheDocument();
    expect(screen.getByLabelText("Redirect to")).toBeInTheDocument();
  });

  it("opens Advanced for a refused save and keeps it open while the error is fixed", async () => {
    const user = userEvent.setup();
    servers = PROXY;
    fakeAPI(DOMAINS_API);
    const { rerender } = render(<Harness initial={redirectState()} />);
    expect(screen.queryByLabelText("Redirect to")).not.toBeInTheDocument();
    rerender(<Harness initial={redirectState()} errors={REDIRECT_ERR} refused={1} />);
    const to = screen.getByLabelText("Redirect to");
    expect(to).toHaveAccessibleDescription(REDIRECT_ERR["redirect-to:r1"]);
    // The message clears with the first keystroke: the field stays.
    rerender(<Harness initial={redirectState()} errors={{}} refused={1} />);
    await user.type(screen.getByLabelText("Redirect to"), "h");
    expect(screen.getByLabelText("Redirect to")).toBeInTheDocument();
  });

  it("opens Advanced again on a second refused save after it was closed", async () => {
    const user = userEvent.setup();
    servers = PROXY;
    fakeAPI(DOMAINS_API);
    const { rerender } = render(<Harness initial={redirectState()} />);
    rerender(<Harness initial={redirectState()} errors={REDIRECT_ERR} refused={1} />);
    expect(screen.getByLabelText("Redirect to")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.queryByLabelText("Redirect to")).not.toBeInTheDocument();
    rerender(<Harness initial={redirectState()} errors={REDIRECT_ERR} refused={2} />);
    expect(screen.getByLabelText("Redirect to")).toBeInTheDocument();
  });
});

describe("AppEditor through Cloudflare Tunnel", () => {
  const QUIET = "People reach the app on the port its compose file publishes.";
  const TUNNEL = { activeServer: { id: "s1", features: { tunnel: true } }, loading: false };
  const API = { "/api/v1/cloudflare/get-connection": connection(), "/api/v1/cloudflare/get-publications": publications() };
  const editor = (initial: AppEditorState) => (
    <NotificationsContext.Provider value={quietNotifications}>
      <Harness initial={initial} />
    </NotificationsContext.Provider>
  );
  const renderEditor = (initial: AppEditorState) => render(editor(initial));

  it("has the Domains section with ingress off once an account is connected", async () => {
    servers = TUNNEL;
    const api = fakeAPI(API);
    renderEditor(emptyEditorState());
    expect(await screen.findByRole("heading", { name: "Domains" })).toBeInTheDocument();
    expect(screen.queryByText(QUIET)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Add hostname" }));
    expect(screen.getByRole("combobox", { name: /^Reached through/ })).toHaveDisplayValue("Cloudflare Tunnel");
    expect(api.calls.map((c) => c.path)).toEqual(["/api/v1/cloudflare/get-connection"]);
  });

  it("points to the Cloudflare settings beside the quiet line without an account", async () => {
    servers = TUNNEL;
    fakeAPI({ "/api/v1/cloudflare/get-connection": notConnected() });
    renderEditor(emptyEditorState());
    expect(await screen.findByText(QUIET)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /publish it through Cloudflare/ })).toHaveAttribute("href", "/settings/cloudflare");
    expect(screen.queryByRole("heading", { name: "Domains" })).not.toBeInTheDocument();
  });

  it("says nothing of Cloudflare on a server without the feature", () => {
    servers = { activeServer: { id: "s1", features: {} }, loading: false };
    const api = fakeAPI({});
    renderEditor(emptyEditorState());
    expect(screen.getByText(QUIET)).toBeInTheDocument();
    expect(screen.queryByText(/Cloudflare/)).not.toBeInTheDocument();
    expect(api.calls).toEqual([]);
  });

  it("says so, with a way to try again, when the account can't be read with ingress off", async () => {
    servers = TUNNEL;
    let answer: unknown = new Error("boom");
    fakeAPI({ "/api/v1/cloudflare/get-connection": () => answer });
    renderEditor(emptyEditorState());
    expect(await screen.findByText(/Couldn't read the Cloudflare domains/)).toBeInTheDocument();
    expect(screen.getByText(QUIET)).toBeInTheDocument();
    answer = connection();
    await userEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("heading", { name: "Domains" })).toBeInTheDocument();
  });

  it("keeps an unsaved row in sight when the account goes away", async () => {
    servers = TUNNEL;
    let answer = connection();
    fakeAPI({ "/api/v1/cloudflare/get-connection": () => answer });
    renderEditor(emptyEditorState());
    await userEvent.click(await screen.findByRole("button", { name: "Add hostname" }));
    await userEvent.selectOptions(screen.getByRole("combobox", { name: /^Reached through/ }), "This server's ingress");
    answer = notConnected();
    act(() => void document.dispatchEvent(new Event("visibilitychange")));
    await flushPending();
    expect(screen.getByLabelText("Hostname")).toBeInTheDocument();
  });

  it("keeps an unsaved row in sight when the server loses the feature", async () => {
    servers = TUNNEL;
    fakeAPI(API);
    const { rerender } = renderEditor(emptyEditorState());
    await userEvent.click(await screen.findByRole("button", { name: "Add hostname" }));
    await userEvent.selectOptions(screen.getByRole("combobox", { name: /^Reached through/ }), "This server's ingress");
    servers = { activeServer: { id: "s1", features: {} }, loading: false };
    rerender(editor(emptyEditorState()));
    expect(screen.getByLabelText("Hostname")).toBeInTheDocument();
  });

  it("says a new address goes live with the save, also of a draft", async () => {
    servers = TUNNEL;
    fakeAPI({ ...API, "/api/v1/cloudflare/check-hostname": { usable: true, reason: "" } });
    renderEditor(emptyEditorState());
    await userEvent.click(await screen.findByRole("button", { name: "Add hostname" }));
    expect(screen.queryByText(/goes live/)).not.toBeInTheDocument();
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "blog");
    expect(await screen.findByText("It goes live as soon as you save, also as a draft.")).toBeInTheDocument();
  });

  it("shows a redirect that is in the way of a Cloudflare address, with ingress off", async () => {
    servers = TUNNEL;
    fakeAPI(API);
    const s = redirectState();
    s.config.ingress!.domains = [{ id: "d1", domain: "old.example.com", upstream_port: 80, ssl: true, via: "cloudflare" }];
    renderEditor(s);
    await userEvent.click(await screen.findByRole("button", { name: "Advanced" }));
    expect(screen.getByLabelText("Redirect hostname")).toHaveValue("old.example.com");
  });
});
