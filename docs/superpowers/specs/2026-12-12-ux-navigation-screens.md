# UX round 3 — navigation and screens

Date: 2026-12-12. The user asked for a UI review with Codex as the reviewer: "improve navigation
to make it logical, improve screens; a simple but powerful modern product", worked on
autonomously overnight. Inputs: screenshots of a live standalone instance (4 demo apps,
1440×900 and 390×844, dark mode, ⌘K) and Codex's review of those plus the code
(`2026-12-12-ux-review-codex.md`, kept verbatim). Frontend only; every feature stays.

## Review findings set aside

- Codex's P0 "Backups and Settings tabs 404": an artifact of the capture script (path URLs
  instead of `?tab=`). Both tabs render; no change.
- "Broken Wiki reads Unknown with no banner": partly the seed (it was created over the API, not
  in this browser), but the gap is real: a deploy failure is session state, so after a reload a
  failed app reads Unknown. Addressed below.
- "Domains missing", "Sign-in methods / Connected apps missing": capability-gated on this
  instance (ingress off, no providers). Unchanged.
- "Server disk 15.3 GB vs 473.9 GB": the instance's data directory sits on a tmpfs; the server
  page reports the data directory's filesystem. The label now says so.

## Navigation (lighter variant: fix scope confusion without reversing earlier rulings)

Kept: one Settings area, the live app list under Apps, the six app tabs, `/settings` opening the
active server's page on a desktop (round 2 ruling).

1. **Sidebar scopes.** The server switcher heads a server group: Apps (live list) and Monitoring.
   A divider, then the organization group: Inbox and Templates (labelled "Organization" when there
   is more than one server, so standalone stays quiet). Settings stays pinned at the bottom.
   The live app list is capped (first 8, then "All apps (N)") so a big server doesn't push the
   rest of the sidebar away.
2. **Settings labels.** No two "General"s: the server's first page is **Overview**, the
   organization's is **Profile**; "Storages" reads **Storage**.
3. **Switching servers keeps you in place** on organization and account settings pages (only the
   active server changes, as on Inbox and Templates).
4. **Account in the user menu.** The account menu gets **Account settings** (Password or Set a
   password), beside Theme and Log out.
5. **New app stays a chooser dialog** (round 1 ruling: a quick modal over the current page); `/new`
   stays for deep links and ⌘K. Codex suggested one page for every entry; declined as churn
   without a user-visible gain.
6. **Phone app tabs.** Below `sm`, Overview, Logs and Configuration show; Backups, Metrics and
   Settings sit in a labelled **More** menu that shows the active item's name.
7. **Palette.** A template result still opens the create form when a server is active (the fast
   path) and now says so ("Create app"); settings entries carry synonyms (volumes, PAT, S3…).

## Screens

- **Apps home:** apps that need attention (failed deploy, restarting, problem, idle) come first
  under "Needs attention"; the agent's Unknown (an app without containers) reads **No
  containers**, an app no report covers yet reads **No status yet**, and a code the UI
  doesn't know reads Unknown (a template's instance list, where 0 is ambiguous, reads Unknown).
- **Failed deploys survive a reload:** a create's deploy failure is remembered in the browser
  (localStorage, one key per app, the time only: the error text can carry an interpolated
  secret, so it stays in the tab that saw it and other tabs read a generic line) until a new
  status report shows the app running, a later save or start clears it, or a day passes.
- **Overview:** the Backups card offers "Set up a backup" only when the app has something to back
  up (same rule as the Backups tab).
- **Templates and the template picker:** search first, a result count, the first 24 results with
  **Show more**; the template page puts **Create app** beside the title and folds the files.
- **Inbox:** one link to notification settings; distinct empty states per filter.
- **Server Docker page:** section counts and jump links; "Other networks" folded with a count.
- **Small:** server Overview labels the disk as the data folder's; Connected apps / Sign-in
  methods tell "not available here" apart from a failed read; API tokens lead with what a token
  is for.

## Out of scope tonight

Cross-server search in ⌘K, a server-scoped variables route, Monitoring layout changes, Logs on
phones, dark-mode token tuning, login illustration. Listed in the PR as follow-ups.
