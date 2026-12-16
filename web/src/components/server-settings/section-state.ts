import { useEffect, useRef, useState } from "react";

import { useNotifications } from "@/context/use-notifications";
import type { ServerSettingsState } from "@/hooks/use-server-settings";
import {
  answerLost,
  updateSettings,
  type Problem,
  type SavedSettings,
  type ServerSettings,
  type SettingsChange,
} from "@/lib/server-settings";

export type SectionName = keyof ServerSettings;

// SectionProps are what every settings section gets from its page: the
// page's one read of the settings, whether the server is online and
// whether its agent knows the section.
export type SectionProps = {
  serverId: string;
  state: ServerSettingsState;
  online: boolean;
  supported: boolean;
};

export const UPDATE_AGENT_HINT = "Update the server's agent to change these settings here.";
export const CHANGED_ON_SERVER = "These settings changed on the server.";
export const ANSWER_LOST = "The server didn't confirm the change. These are the settings it last reported.";

type Loaded<V> = { value: V; key: string; base: string };

// keyOf names a section's stored values: its base, else (an older agent
// answers none) the values themselves.
const keyOf = (value: unknown, base: string | undefined) => base || JSON.stringify(value);

// useSectionForm keeps a form of one section: the values and base it was
// loaded with, and the fields as typed. News from the server replaces a
// form without changes; one with changes keeps them and reads
// changedOnServer until reloaded.
export function useSectionForm<V, F>(section: SectionName, state: ServerSettingsState, toForm: (v: V) => F) {
  const stored = state.answer?.settings[section] as V | undefined;
  const base = state.answer?.bases[section];
  const latestKey = stored === undefined ? null : keyOf(stored, base);
  const [loaded, setLoaded] = useState<Loaded<V> | null>(null);
  const [form, setForm] = useState<F | null>(null);
  const dirty = !!loaded && !!form && JSON.stringify(form) !== JSON.stringify(toForm(loaded.value));

  const take = (value: V, b: string | undefined) => {
    setLoaded({ value, key: keyOf(value, b), base: b ?? "" });
    setForm(toForm(value));
  };
  // Adjusted while rendering: a clean form follows the latest answer.
  if (stored !== undefined && latestKey !== null && (!loaded || (!dirty && loaded.key !== latestKey))) take(stored, base);

  return {
    stored,
    loaded,
    form,
    setForm,
    dirty,
    changedOnServer: dirty && latestKey !== null && loaded !== null && loaded.key !== latestKey,
    // reloadForm drops the changes and shows the latest answer.
    reloadForm: () => {
      if (stored !== undefined) take(stored, base);
    },
    reset: () => {
      if (loaded) setForm(toForm(loaded.value));
    },
    take,
  };
}

// saveRepairs tells whether saving the section, even unchanged, clears one
// of its open problems: a missing section or value, a hand edit not applied
// yet, or paused backup cleanup. Never while the file can't be read: the
// agent refuses every save then.
export function saveRepairs(problems: Problem[] | undefined, section: SectionName): boolean {
  if (!problems || problems.some((p) => p.id === "file.read")) return false;
  return problems.some(
    (p) =>
      p.id === `section.${section}` ||
      p.id.startsWith(`value.${section}.`) ||
      p.id === `${section}.pending` ||
      (section === "backups" && p.id === "backups.cleanup"),
  );
}

export type Confirmation = { title: string; description: string; confirmLabel: string };

// useStillHere tells whether a call begun for serverId may still show its
// outcome: the component is mounted and shows that server.
export function useStillHere(serverId: string): (id: string) => boolean {
  const alive = useRef(true);
  const current = useRef(serverId);
  useEffect(() => {
    current.current = serverId;
  }, [serverId]);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  return (id: string) => alive.current && current.current === id;
}

// useSectionSave saves one section with the base its form was loaded
// with. A refusal keeps the changes, shows the agent's text as is and
// reads the settings again; a lost answer drops the changes, says so and
// reads the settings again. A save that ends once the page closed or shows
// another server shows nothing.
export function useSectionSave(section: SectionName, { serverId, state }: Pick<SectionProps, "serverId" | "state">) {
  const { waitFor } = useNotifications();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [lost, setLost] = useState(false);
  const [warning, setWarning] = useState("");
  const stillHere = useStillHere(serverId);

  const run = async <V, F>(
    value: V,
    form: Pick<ReturnType<typeof useSectionForm<V, F>>, "loaded" | "take" | "reset">,
    opts: { onSaved?: (out: SavedSettings) => void } = {},
  ) => {
    setSaving(true);
    setError("");
    setLost(false);
    setWarning("");
    const id = serverId;
    try {
      const change = { [section]: value } as SettingsChange;
      const out = await updateSettings(waitFor, id, change, { [section]: form.loaded?.base ?? "" });
      if (!stillHere(id)) return;
      state.accept(out);
      const saved = out.settings[section] as V | undefined;
      form.take(saved ?? value, out.bases?.[section]);
      setWarning(out.warning ?? "");
      opts.onSaved?.(out);
    } catch (e) {
      if (!stillHere(id)) return;
      if (answerLost(e)) {
        setLost(true);
        form.reset();
        void state.reload();
      } else {
        // A refusal keeps the edits; reading again shows whether the
        // server's settings changed meanwhile (then Reload is offered).
        setError(e instanceof Error && e.message ? e.message : "Couldn't save the settings");
        void state.reload();
      }
    } finally {
      setSaving(false);
    }
  };

  return { saving, error, lost, warning, run };
}

// parseNumber reads a typed number: its value, or why it can't be saved.
// allowZero admits 0 below min (0 = off, or no limit).
export function parseNumber(
  text: string,
  { min, max, integer = true, allowZero = false }: { min: number; max: number; integer?: boolean; allowZero?: boolean },
): { value: number } | { error: string } {
  const t = text.trim();
  const n = Number(t);
  if (t === "" || !Number.isFinite(n)) return { error: "Enter a number." };
  if (integer && !Number.isInteger(n)) return { error: "Enter a whole number." };
  if (allowZero && n === 0) return { value: 0 };
  if (n < min) return { error: allowZero ? `0, or at least ${min}.` : `At least ${min}.` };
  if (n > max) return { error: `At most ${max}.` };
  return { value: n };
}
