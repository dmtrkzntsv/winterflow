import type { AppDetailPayload, AppsContextValue } from "@/context/apps-context-base";
import { buildSavePayload, stateFromDetail } from "@/lib/app-editor-io";
import { DEFAULT_APP_COLOR } from "@/lib/app-look";
import { appSaves, STALE_APP_TEXT } from "@/lib/app-saves";

// AppDetailsInput is what Settings → General edits.
export type AppDetailsInput = { name: string; icon: string; color: string; description: string };

export type AppDetailsDeps = Pick<AppsContextValue, "rename" | "getApp" | "getRevisions" | "getPublicKey" | "saveApp">;

const FIELDS = ["name", "icon", "color", "description"] as const;

// detailsOf is what a read of the app says of its details, as the form shows
// them; name stands in for one the app doesn't have.
export function detailsOf(appId: string, detail: AppDetailPayload, name: string): AppDetailsInput {
  const { config } = stateFromDetail(appId, detail);
  return {
    name: config.name || name,
    icon: config.icon ?? "",
    color: config.color || DEFAULT_APP_COLOR,
    description: config.description ?? "",
  };
}

// changedDetails are the fields that differ; spaces around a name don't count.
export function changedDetails(a: AppDetailsInput, b: AppDetailsInput) {
  return FIELDS.filter((f) => (f === "name" ? a[f].trim() !== b[f].trim() : a[f] !== b[f]));
}

// saveAppDetails saves Settings → General. base is what the read the form
// was filled from answered ("": an agent that compares nothing; null: the
// form could not read the app). The app is read again, for its files and
// variables, and when it is no longer the one the form shows nothing is
// changed: it throws STALE_APP_TEXT, as the agent does for a change that
// comes later still.
//
// A new name goes through the rename route: a commit that redeploys nothing.
// The icon, colour and description go through the app's own save (a new
// version, with the files and variables as stored; only the fields that
// changed are replaced). That save redeploys only a running app with nothing
// undeployed; for a stopped app, or one with an undeployed draft, it is kept
// as a draft, so a colour never starts an app or deploys someone's draft —
// it goes live with the app's next deploy.
export async function saveAppDetails(
  deps: AppDetailsDeps,
  appId: string,
  base: string | null,
  before: AppDetailsInput,
  after: AppDetailsInput,
  running: boolean,
): Promise<{ renamed: boolean; saved: "none" | "deployed" | "draft" }> {
  const name = after.name.trim();
  const renamed = name !== before.name.trim();
  const icon = after.icon !== before.icon;
  const color = after.color !== before.color;
  const description = after.description !== before.description;

  const detail = await deps.getApp(appId);
  const state = stateFromDetail(appId, detail);
  const stored = detailsOf(appId, detail, before.name);
  let current = detail.base ?? "";
  const same =
    base !== null
      ? current === base
      : changedDetails(before, after).every((f) => stored[f] === before[f]);
  if (!same) throw new Error(STALE_APP_TEXT);

  if (renamed) current = await deps.rename(appId, name, current);
  if (!icon && !color && !description) return { renamed, saved: "none" };

  state.config = {
    ...state.config,
    ...(renamed ? { name } : {}),
    ...(icon ? { icon: after.icon } : {}),
    ...(color ? { color: after.color } : {}),
    ...(description ? { description: after.description } : {}),
  };
  const revisions = await deps.getRevisions(appId);
  const hasDraft = revisions.deployed !== "" && revisions.current !== revisions.deployed;
  const draft = !running || hasDraft;
  const payload = await buildSavePayload(state, deps.getPublicKey, appId);
  await deps.saveApp({ ...payload, ...appSaves({ base: current }).next(), draft });
  return { renamed, saved: draft ? "draft" : "deployed" };
}
