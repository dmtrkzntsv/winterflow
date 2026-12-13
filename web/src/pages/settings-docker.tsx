import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Plus } from "lucide-react";
import { toast } from "sonner";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { Disclosure } from "@/components/disclosure";
import { EmptyState } from "@/components/empty-state";
import { ListPlaceholder } from "@/components/list-placeholder";
import { PageHeader } from "@/components/page-header";
import { RemoveButton } from "@/components/remove-button";
import { ResponsiveDialog } from "@/components/responsive-dialog";
import { Row, RowList, Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useApps } from "@/context/use-apps";
import type { Docker, Network, Registry } from "@/context/use-docker";
import { useConfirmTarget } from "@/hooks/use-confirm-target";
import { returnFocusTo } from "@/lib/focus";
import { groupNetworks, type ListedNetwork } from "@/lib/networks";
import { VolumesSection } from "@/pages/settings-volumes";

const errorText = (e: unknown) => (e instanceof Error ? e.message : undefined);

// useResourceList lists one kind of Docker resource and lists it again on
// demand; a failure keeps the last list and says what went wrong.
function useResourceList<T>(fetchList: () => Promise<T[]>, what: string) {
  const [items, setItems] = useState<T[] | null>(null);
  const [loading, setLoading] = useState(true);
  const reload = useCallback(async () => {
    setLoading(true);
    try {
      setItems(await fetchList());
    } catch (e) {
      toast.error(`Couldn't load ${what}`, { description: errorText(e) });
    } finally {
      setLoading(false);
    }
  }, [fetchList, what]);
  useEffect(() => {
    void reload();
  }, [reload]);
  return { items, loading, reload };
}

function AddRegistryDialog({
  docker,
  open,
  onOpenChange,
  onAdded,
}: {
  docker: Docker;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onAdded: () => Promise<void>;
}) {
  const [form, setForm] = useState({ address: "", username: "", password: "" });
  const [busy, setBusy] = useState(false);
  const canAdd = form.address.trim() !== "" && form.username.trim() !== "" && !busy;

  // The typed password must not outlive the dialog.
  const changeOpen = (next: boolean) => {
    if (!next) setForm({ address: "", username: "", password: "" });
    onOpenChange(next);
  };

  const add = async () => {
    setBusy(true);
    try {
      // useDocker encrypts the password with the server's key.
      await docker.createRegistry(form.address.trim(), form.username.trim(), form.password);
      toast.success("Registry added");
      changeOpen(false);
      await onAdded();
    } catch (e) {
      toast.error("Couldn't add the registry", { description: errorText(e) });
    } finally {
      setBusy(false);
    }
  };

  const field = (key: keyof typeof form, id: string, label: string, props: { type?: string; placeholder?: string } = {}) => (
    <div className="grid gap-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Input
        id={id}
        type={props.type ?? "text"}
        placeholder={props.placeholder}
        autoComplete="off"
        spellCheck={false}
        value={form[key]}
        onChange={(e) => setForm((f) => ({ ...f, [key]: e.target.value }))}
      />
    </div>
  );

  return (
    <ResponsiveDialog
      open={open}
      onOpenChange={changeOpen}
      title="Add registry"
      description="The password is encrypted in your browser; only this server can read it."
      footer={
        <>
          <Button type="button" variant="outline" onClick={() => changeOpen(false)}>
            Cancel
          </Button>
          <Button type="submit" form="registry-form" disabled={!canAdd}>
            {busy ? "Adding…" : "Add"}
          </Button>
        </>
      }
    >
      <form
        id="registry-form"
        className="grid gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (canAdd) void add();
        }}
      >
        {field("address", "reg-addr", "Address", { placeholder: "registry.example.com" })}
        {field("username", "reg-user", "Username")}
        {field("password", "reg-pass", "Password", { type: "password" })}
      </form>
    </ResponsiveDialog>
  );
}

function RegistriesSection({ docker, onCount }: { docker: Docker; onCount?: (count: number | null) => void }) {
  const { items, loading, reload } = useResourceList<Registry>(docker.listRegistries, "registries");
  const count = items === null ? null : items.length;
  useEffect(() => onCount?.(count), [onCount, count]);
  const [adding, setAdding] = useState(false);
  const removal = useConfirmTarget<Registry>();
  // A removed row takes its button along: focus then goes to Add registry.
  const opener = useRef<HTMLElement | null>(null);
  const addButton = useRef<HTMLButtonElement | null>(null);

  const remove = async (address: string) => {
    try {
      await docker.deleteRegistry(address);
      toast.success("Registry removed");
      await reload();
    } catch (e) {
      toast.error("Couldn't remove the registry", { description: errorText(e) });
      throw e;
    }
  };

  return (
    <Section
      title="Registries"
      description="Private image registries apps on this server can pull from."
      actions={
        <>
          <Button ref={addButton} size="sm" variant="outline" onClick={() => setAdding(true)}>
            <Plus className="size-4" /> Add registry
          </Button>
        </>
      }
    >
      {items === null ? (
        <ListPlaceholder loading={loading} failed="Couldn't load registries." onRetry={() => void reload()} />
      ) : items.length === 0 ? (
        <EmptyState title="No registries. Add one to pull private images." />
      ) : (
        <RowList label="Registries">
          {items.map((r) => (
            <Row
              key={r.address}
              title={<span className="font-mono">{r.address}</span>}
              actions={
                <RemoveButton
                  label={`Remove registry ${r.address}`}
                  onClick={(trigger) => {
                    opener.current = trigger;
                    removal.ask(r);
                  }}
                />
              }
            />
          ))}
        </RowList>
      )}
      <AddRegistryDialog docker={docker} open={adding} onOpenChange={setAdding} onAdded={reload} />
      <ConfirmDialog
        open={removal.open}
        onOpenChange={removal.onOpenChange}
        title={`Remove ${removal.target?.address ?? "this registry"}?`}
        description="Apps on this server can't pull private images from it until you add it again."
        confirmLabel="Remove registry"
        pendingLabel="Removing…"
        onCloseAutoFocus={(e) => returnFocusTo(opener, addButton)(e)}
        onConfirm={() => (removal.target ? remove(removal.target.address) : undefined)}
      />
    </Section>
  );
}

function CreateNetworkDialog({
  docker,
  open,
  onOpenChange,
  onCreated,
}: {
  docker: Docker;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: () => Promise<void>;
}) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const canCreate = name.trim() !== "" && !busy;

  const changeOpen = (next: boolean) => {
    if (!next) setName("");
    onOpenChange(next);
  };

  const create = async () => {
    setBusy(true);
    try {
      await docker.createNetwork(name.trim());
      toast.success("Network created");
      changeOpen(false);
      await onCreated();
    } catch (e) {
      toast.error("Couldn't create the network", { description: errorText(e) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <ResponsiveDialog
      open={open}
      onOpenChange={changeOpen}
      title="Add network"
      description="A network apps can join to reach each other by name."
      footer={
        <>
          <Button type="button" variant="outline" onClick={() => changeOpen(false)}>
            Cancel
          </Button>
          <Button type="submit" form="network-form" disabled={!canCreate}>
            {busy ? "Creating…" : "Create"}
          </Button>
        </>
      }
    >
      <form
        id="network-form"
        className="grid gap-1.5"
        onSubmit={(e) => {
          e.preventDefault();
          if (canCreate) void create();
        }}
      >
        <Label htmlFor="net-name">Name</Label>
        <Input
          id="net-name"
          placeholder="my-network"
          autoComplete="off"
          spellCheck={false}
          className="font-mono"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
      </form>
    </ResponsiveDialog>
  );
}

// NetworksSection is the server's Docker networks grouped like the
// volumes: each app's under its name (its compose project's networks: a
// leftover one can be removed, Docker refuses one still in use) first, the
// rest folded under "Other networks (N)" (open by itself when no app has a
// network, and opened when one is added, so a new network is in sight).
// Docker's built-in ones are behind a switch beside Add network, listed
// last and never removable. Rows name a network without its project prefix; the full name
// and id are on hover.
function NetworksSection({ docker, onCount }: { docker: Docker; onCount?: (count: number | null) => void }) {
  const { apps } = useApps();
  const { items, loading, reload } = useResourceList<Network>(docker.listNetworks, "networks");
  const [creating, setCreating] = useState(false);
  const [showBuiltin, setShowBuiltin] = useState(false);
  // null: the disclosure follows its default (open without app networks).
  const [otherOpen, setOtherOpen] = useState<boolean | null>(null);
  const removal = useConfirmTarget<Network>();
  const opener = useRef<HTMLElement | null>(null);
  const addButton = useRef<HTMLButtonElement | null>(null);
  const { groups, builtin } = useMemo(() => groupNetworks(items ?? [], apps), [items, apps]);
  const appGroups = groups.filter((g) => g.appId);
  const other = groups.find((g) => !g.appId)?.networks ?? [];
  // The count beside the page's jump link: the networks one can manage
  // (Docker's built-in ones left out, like the list does by default).
  const manageable = items === null ? null : items.length - builtin.length;
  useEffect(() => onCount?.(manageable), [onCount, manageable]);

  const remove = async (name: string) => {
    try {
      await docker.deleteNetwork(name);
      toast.success("Network removed");
      await reload();
    } catch (e) {
      toast.error("Couldn't remove the network", { description: errorText(e) });
      throw e;
    }
  };

  const row = ({ network: n, short }: ListedNetwork, removable: boolean) => (
    <Row
      key={n.id ?? n.name}
      title={
        <span className="font-mono" title={[n.name, n.id ? `id ${n.id}` : ""].filter(Boolean).join(" · ")}>
          {short}
        </span>
      }
      description={[n.driver, n.scope].filter(Boolean).join(" · ") || undefined}
      actions={
        removable ? (
          <RemoveButton
            label={`Remove network ${n.name}`}
            onClick={(trigger) => {
              opener.current = trigger;
              removal.ask(n);
            }}
          />
        ) : null
      }
    />
  );

  return (
    <Section
      title="Networks"
      description="Docker networks on this server."
      actions={
        <>
          {builtin.length > 0 ? (
            <div className="flex items-center gap-2 text-sm">
              <Switch id="net-show-builtin" checked={showBuiltin} onCheckedChange={setShowBuiltin} />
              <Label htmlFor="net-show-builtin" className="font-normal text-muted-foreground">
                Show {builtin.length} built-in
              </Label>
            </div>
          ) : null}
          <Button ref={addButton} size="sm" variant="outline" onClick={() => setCreating(true)}>
            <Plus className="size-4" /> Add network
          </Button>
        </>
      }
    >
      {items === null ? (
        <ListPlaceholder loading={loading} failed="Couldn't load networks." onRetry={() => void reload()} />
      ) : (
        <div className="space-y-3">
          {appGroups.length === 0 && other.length === 0 && !(showBuiltin && builtin.length > 0) ? (
            <EmptyState title="No networks yet." />
          ) : null}
          {appGroups.map((g) => (
            <div key={g.appId} className="space-y-1.5">
              <h3 className="px-1 text-xs font-medium text-muted-foreground">{g.label}</h3>
              <RowList label={g.label}>{g.networks.map((n) => row(n, true))}</RowList>
            </div>
          ))}
          {other.length > 0 ? (
            <Disclosure
              label={`Other networks (${other.length})`}
              open={otherOpen ?? appGroups.length === 0}
              onOpenChange={setOtherOpen}
            >
              <RowList label="Other">{other.map((n) => row(n, true))}</RowList>
            </Disclosure>
          ) : null}
          {showBuiltin && builtin.length > 0 ? (
            <div className="space-y-1.5">
              <h3 className="px-1 text-xs font-medium text-muted-foreground">Built-in</h3>
              <RowList label="Built-in">{builtin.map((n) => row({ network: n, short: n.name }, false))}</RowList>
            </div>
          ) : null}
        </div>
      )}
      <CreateNetworkDialog docker={docker} open={creating} onOpenChange={setCreating} onCreated={async () => {
          // A created network has no app, so it lands under Other: open it.
          setOtherOpen(true);
          await reload();
        }}
      />
      <ConfirmDialog
        open={removal.open}
        onOpenChange={removal.onOpenChange}
        title={`Remove network ${removal.target?.name ?? ""}?`}
        description={
          groups.some((g) => g.appId && g.networks.some((x) => x.network === removal.target))
            ? "Containers still attached to it keep Docker from removing it. If the app still uses it, its next deploy creates it again."
            : "Containers still attached to it keep Docker from removing it."
        }
        confirmLabel="Remove network"
        pendingLabel="Removing…"
        onCloseAutoFocus={(e) => returnFocusTo(opener, addButton)(e)}
        onConfirm={() => (removal.target ? remove(removal.target.name) : undefined)}
      />
    </Section>
  );
}

type Counts = Record<"registries" | "networks" | "volumes", number | null>;

const JUMPS: { key: keyof Counts; label: string }[] = [
  { key: "registries", label: "Registries" },
  { key: "networks", label: "Networks" },
  { key: "volumes", label: "Volumes" },
];

const anchor = (key: keyof Counts) => `docker-${key}`;

// JumpLinks is the page's short contents: each section with how many it
// lists (once read), a click scrolls to it and moves focus there, so the
// keyboard goes on from the section and a screen reader announces it.
function JumpLinks({ counts }: { counts: Counts }) {
  return (
    <nav aria-label="Sections" className="flex flex-wrap items-center gap-x-1 text-sm text-muted-foreground">
      {JUMPS.map(({ key, label }, i) => (
        <span key={key} className="inline-flex items-center gap-x-1">
          {i > 0 ? <span aria-hidden>·</span> : null}
          <a
            href={`#${anchor(key)}`}
            className="inline-flex min-h-10 items-center gap-1.5 rounded-md px-1 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:min-h-8"
            onClick={(e) => {
              // Scroll without touching the router's URL.
              e.preventDefault();
              const target = document.getElementById(anchor(key));
              target?.scrollIntoView?.({ block: "start" });
              target?.focus({ preventScroll: true });
            }}
          >
            {label}{" "}
            {counts[key] === null ? null : <span className="font-medium tabular-nums text-foreground">{counts[key]}</span>}
          </a>
        </span>
      ))}
    </nav>
  );
}

// DockerSettings is Settings → Server → Docker: the server's registries,
// networks and volumes as sections of one page, with jump links on top.
export function DockerSettings({ docker }: { docker: Docker }) {
  const [counts, setCounts] = useState<Counts>({ registries: null, networks: null, volumes: null });
  const setRegistries = useCallback((n: number | null) => setCounts((c) => ({ ...c, registries: n })), []);
  const setNetworks = useCallback((n: number | null) => setCounts((c) => ({ ...c, networks: n })), []);
  const setVolumes = useCallback((n: number | null) => setCounts((c) => ({ ...c, volumes: n })), []);
  return (
    <div className="space-y-8">
      <div className="space-y-2">
        <PageHeader title="Docker" subtitle="Registries, networks and volumes on this server." />
        <JumpLinks counts={counts} />
      </div>
      <div id={anchor("registries")} tabIndex={-1} className="scroll-mt-20 rounded-md focus:outline-none lg:scroll-mt-6">
        <RegistriesSection docker={docker} onCount={setRegistries} />
      </div>
      <div id={anchor("networks")} tabIndex={-1} className="scroll-mt-20 rounded-md focus:outline-none lg:scroll-mt-6">
        <NetworksSection docker={docker} onCount={setNetworks} />
      </div>
      <div id={anchor("volumes")} tabIndex={-1} className="scroll-mt-20 rounded-md focus:outline-none lg:scroll-mt-6">
        <VolumesSection docker={docker} onCount={setVolumes} />
      </div>
    </div>
  );
}
