import { newUUID } from "@/lib/uuid";

// STALE_APP_TEXT is the agent's refusal of a save or rename based on an
// older read of the app (command.StaleAppText; a test reads it from the Go
// source).
export const STALE_APP_TEXT = "This app was changed meanwhile. Reload and try again.";

export function isStaleApp(message: string): boolean {
  return message.includes(STALE_APP_TEXT);
}

// APP_CREATED_TEXT starts the agent's refusal of a create whose app exists
// and was changed since (errAppCreated; a test reads it from the Go source).
export const APP_CREATED_TEXT = "This app was already created";

export function isAppCreated(message: string): boolean {
  return message.includes(APP_CREATED_TEXT);
}

// MAX_AFTER is how many earlier saves a save may name (command.MaxSaveAfter).
const MAX_AFTER = 50;

// SaveCheck is what a save says about itself, by its save-app names: the
// read it was based on, its own id, and the same editor's saves since that
// read. new_app_id is the id a new app is to get.
export type SaveCheck = { base?: string; save_id: string; after: string[]; new_app_id?: string };

export type AppSaves = { next: () => SaveCheck };

// appSaves counts one editor's saves since it read the app, or since a
// create form was opened: take next() for each save just before sending it.
// Every one of them is named by the later ones whatever became of it: a
// refused, failed or unanswered save may have changed the app. An agent that
// compares nothing answers no base, so none is sent.
export function appSaves(from: { base?: string; newAppId?: string }): AppSaves {
  const sent: string[] = [];
  return {
    next: () => {
      const after = sent.slice(-MAX_AFTER);
      const save_id = newUUID();
      sent.push(save_id);
      return {
        ...(from.base ? { base: from.base } : {}),
        ...(from.newAppId ? { new_app_id: from.newAppId } : {}),
        save_id,
        after,
      };
    },
  };
}
