import { useEffect, useRef, useState } from "react";
import { Lock } from "lucide-react";

import { Switch } from "@/components/ui/switch";
import { Disclosure } from "@/components/disclosure";
import { EditorSection } from "@/components/editor-section";
import { FilesSection } from "@/components/files-section";
import { GitSourceFields } from "@/components/git-source-fields";
import { ImageVersions } from "@/components/image-versions";
import { CloudflareAddresses } from "@/components/cloudflare/cloudflare-addresses";
import { PortOnly } from "@/components/cloudflare/publish-offer";
import { DeclaredVariablesForm } from "@/components/declared-variables-form";
import { AddressRows, RedirectRows, type IngressRowsProps } from "@/components/ingress-editor";
import { PortsPanel } from "@/components/ports-panel";
import { SharedVariablesHint } from "@/components/shared-variables-hint";
import { VariablesEditor } from "@/components/variables-editor";
import { useCloudflareAddresses } from "@/context/cloudflare-addresses";
import { useServers } from "@/context/use-servers";
import { useRegistrations } from "@/hooks/use-registrations";
import { useSharedNames } from "@/hooks/use-shared-names";
import { addressesChanged, newGitSource, redirectsShown } from "@/lib/app-editor-io";
import { imageRefs } from "@/lib/compose-images";
import { declaredRow } from "@/lib/declared-variables";
import { hasErrorIn, type FieldErrors } from "@/lib/field-errors";
import {
  isComposeFile,
  TUNNEL,
  type AppEditorState,
  type AppSourceConfig,
  type IngressDomain,
  type StorageVariable,
} from "@/types/app-config";

type Props = {
  state: AppEditorState;
  onChange: (next: AppEditorState) => void;
  // errors are editorErrors' messages, each shown by its field.
  errors?: FieldErrors;
  // refused counts the saves the panel refused: each one opens "Advanced"
  // when a redirect in it is bad (opened for good, so fixing the field
  // doesn't fold it away under the cursor).
  refused?: number;
  // keepDomains: the editor saw ingress on. Its Domains stay when ingress
  // is switched off meanwhile, each saying so.
  keepDomains?: boolean;
  // savedDomains are the app's addresses as loaded: what a Cloudflare
  // address's status is about.
  savedDomains?: readonly IngressDomain[];
};

const NONE_SAVED: readonly IngressDomain[] = [];

// AppEditor is the Configuration tab's body: only what runs — files,
// variables, domains and the Git source — with redirects and image
// versions under "Advanced". The app's name, icon, colour and description
// live in its Settings. Secrets are flagged here and encrypted by the save.
export function AppEditor({ state, onChange, errors = {}, refused = 0, keepDomains = false, savedDomains = NONE_SAVED }: Props) {
  const { activeServer, loading: serversLoading } = useServers();
  const serverId = activeServer?.id ?? "";
  const featureOn = Boolean(activeServer?.features?.ingress);
  const ingressOn = keepDomains || featureOn;
  const redirectsOn = redirectsShown(state, ingressOn, savedDomains);
  const shared = useSharedNames(activeServer?.id);
  const { registrations, refresh } = useRegistrations(serverId, ingressOn);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [seenRefused, setSeenRefused] = useState(refused);
  if (refused !== seenRefused) {
    setSeenRefused(refused);
    if (hasErrorIn(errors, "redirect-")) setAdvancedOpen(true);
  }
  const rows = {
    state,
    onChange,
    appId: state.config.id || undefined,
    serverId,
    registrations,
    onRefresh: refresh,
    errors,
  };
  const declaredNames = new Set((state.declared ?? []).map((d) => d.name));
  // The rows the declared variables' form edits.
  const declaredIds = new Set(
    (state.declared ?? []).flatMap((d) => {
      const row = declaredRow(state, d);
      return row ? [row.id] : [];
    }),
  );
  const hasImages = state.config.files.some(
    (f) => isComposeFile(f.filename) && imageRefs(state.files[f.id] ?? "").length > 0,
  );

  return (
    <div>
      <FilesSection
        errors={errors}
        files={state.config.files}
        contents={state.files}
        onChange={(files, contents) =>
          onChange({ ...state, config: { ...state.config, files }, files: contents })
        }
        description="Written into the app's folder. Mark a file secret to encrypt it for this server only."
        emptyNote={
          state.config.source ? "The repository's compose file runs; add files here only to override it." : undefined
        }
        imageChips={false}
      />

      <EditorSection
        title="Variables"
        description={
          <>
            Used in files as <code>{"${NAME}"}</code>, including organization and server variables. Secret values are
            encrypted in your browser.
          </>
        }
      >
        <DeclaredVariablesForm state={state} onChange={onChange} errors={errors} />
        {declaredNames.size > 0 ? <h3 className="pt-2 text-sm font-medium">Other variables</h3> : null}
        <VariablesEditor
          state={state}
          onChange={onChange}
          shared={shared}
          errors={errors}
          emptyNote={state.storageVariables.length === 0 && declaredNames.size === 0}
          hidden={declaredIds}
        />
        <SharedVariablesHint shared={shared} />
        <StorageVariableRows vars={state.storageVariables} />
      </EditorSection>

      {(state.expose ?? []).length > 0 ? (
        <EditorSection title="Ports" description="The ports the compose file exposes, on the server's own port numbers.">
          <PortsPanel state={state} onChange={onChange} serverIp={activeServer?.capabilities?.server_ip} errors={errors} />
        </EditorSection>
      ) : null}

      {/* activeServer is null while get-servers is in flight: render
          nothing until it resolves so a server with the proxy doesn't
          flash the "no proxy" line. */}
      {serversLoading && !keepDomains ? null : (
        <CloudflareAddresses
          serverId={serverId}
          appId={rows.appId}
          feature={Boolean(activeServer?.features?.tunnel)}
          ingressOn={featureOn || serversLoading}
          saved={savedDomains}
          drafts
        >
          <DomainsSection ingressOn={ingressOn} rows={rows} />
        </CloudflareAddresses>
      )}

      <GitSource state={state} onChange={onChange} errors={errors} />

      {redirectsOn || hasImages ? (
        <Disclosure label="Advanced" open={advancedOpen} onOpenChange={setAdvancedOpen} className="border-t pt-4">
          {redirectsOn ? (
            <EditorSection title="Redirects" description="Send a hostname, or a path on it, to another address.">
              <RedirectRows {...rows} />
            </EditorSection>
          ) : null}
          {hasImages ? (
            <EditorSection title="Image versions" description="Pick another tag for an image a compose file uses.">
              <ImageVersions
                files={state.config.files}
                contents={state.files}
                onReplace={(fileId, oldRef, newRef) =>
                  onChange({
                    ...state,
                    files: { ...state.files, [fileId]: (state.files[fileId] ?? "").split(oldRef).join(newRef) },
                  })
                }
              />
            </EditorSection>
          ) : null}
        </Disclosure>
      ) : null}
    </div>
  );
}

// DomainsSection is where people reach the app. Without the proxy, and
// without Cloudflare to publish through, it is only one quiet line.
function DomainsSection({ ingressOn, rows }: { ingressOn: boolean; rows: IngressRowsProps }) {
  const cf = useCloudflareAddresses();
  const published = [...cf.saved, ...(rows.state.config.ingress?.domains ?? [])].some((d) => d.via === TUNNEL);
  // An edit made while there was a choice stays in sight: it is saved, and
  // may be what Save refuses.
  const edited = addressesChanged(rows.state, cf.saved);
  if (!ingressOn && !published && !edited && !(cf.feature && cf.connection?.connected)) {
    // The next section begins with a line.
    return (
      <div className="pb-6">
        <PortOnly />
      </div>
    );
  }
  return (
    <EditorSection
      title="Domains"
      description={ingressOn ? "Where people reach the app. Each domain sets how HTTPS works." : "Where people reach the app."}
    >
      <div className="space-y-2">
        <h3 className="text-sm font-medium">Addresses</h3>
        <AddressRows {...rows} />
      </div>
    </EditorSection>
  );
}

// GitSource is the app's Git source when it has one; otherwise a closed
// "Deploy from Git" holding the switch that adds one. The switch lives in a
// different place in the two states, so toggling it hands keyboard focus to
// its counterpart (the new switch, or the closed disclosure's button).
function GitSource({
  state,
  onChange,
  errors,
}: {
  state: AppEditorState;
  onChange: (next: AppEditorState) => void;
  errors: FieldErrors;
}) {
  const source = state.config.source;
  const setSource = (next: AppSourceConfig | undefined) =>
    onChange({ ...state, config: { ...state.config, source: next } });
  const root = useRef<HTMLDivElement>(null);
  const keepFocus = useRef(false);
  const hasSource = Boolean(source);
  useEffect(() => {
    if (!keepFocus.current) return;
    keepFocus.current = false;
    const el = root.current?.querySelector<HTMLElement>('[role="switch"]') ?? root.current?.querySelector<HTMLElement>("button");
    el?.focus();
  }, [hasSource]);
  const toggle = (
    <Switch
      aria-label="Deploy from Git"
      checked={Boolean(source)}
      onCheckedChange={(on) => {
        keepFocus.current = true;
        setSource(on ? (source ?? newGitSource()) : undefined);
      }}
    />
  );
  return (
    <div ref={root}>
      {source ? (
        <EditorSection
          title="Git source"
          description="The repository the app runs. Turn it off to run only the files above."
          inlineAction
          action={toggle}
        >
          <GitSourceFields
            source={source}
            token={state.sourceToken || ""}
            onSource={(patch) => setSource({ ...source, ...patch })}
            onToken={(sourceToken) => onChange({ ...state, sourceToken })}
            errors={errors}
          />
          <p className="text-xs text-muted-foreground">
            No compose file in the repository? Add a root <code>compose.yml</code> under Files — the clone is available
            at <code>./source</code>.
          </p>
        </EditorSection>
      ) : (
        <Disclosure label="Deploy from Git" className="border-t pt-4">
          <div className="flex items-start justify-between gap-4 rounded-md border p-3">
            <p className="text-sm text-muted-foreground">
              Clone a repository and run its compose file, redeploying on new commits. While this is off, the files
              above are the whole app.
            </p>
            {toggle}
          </div>
        </Disclosure>
      )}
    </div>
  );
}

// StorageVariableRows lists the WF_STORAGE_ variables the compose files
// reference, read-only: their values come from the server's storages (Settings
// → Storages), and a secret only says it is one.
function StorageVariableRows({ vars }: { vars: StorageVariable[] }) {
  if (vars.length === 0) return null;
  return (
    <ul aria-label="Storage variables" className="mt-2 divide-y rounded-md border bg-muted/30">
      {vars.map((v) => (
        <li key={v.name} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2 text-sm">
          <code className="font-mono [overflow-wrap:anywhere]">{v.name}</code>
          {v.secret ? (
            <span className="flex items-center gap-1 font-mono text-xs text-muted-foreground">
              <Lock className="size-3" /> Secret
            </span>
          ) : null}
          <span className="ml-auto text-xs text-muted-foreground">
            provided by storage <code className="font-mono">{v.storage}</code>
          </span>
        </li>
      ))}
    </ul>
  );
}
