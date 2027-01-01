import type { AppsContextValue } from "@/context/apps-context-base";
import { buildSavePayload, stateFromDetail } from "@/lib/app-editor-io";
import { appSaves, STALE_APP_TEXT } from "@/lib/app-saves";

// AppDetailsInput is what Settings → General edits.
export type AppDetailsInput = { name: string; icon: string; color: string; description: string };

export type AppDetailsDeps = Pick<AppsContextValue, "rename" | "getApp" | "getRevisions" | "getPublicKey" | "saveApp">;

const FIELDS = ["name", "icon", "color", "description"] as const;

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
  let current = detail.base ?? "";
  const same =
    base !== null
      ? current === base
      : FIELDS.every((f) => after[f] === before[f] || (state.config[f] || before[f]) === before[f]);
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
