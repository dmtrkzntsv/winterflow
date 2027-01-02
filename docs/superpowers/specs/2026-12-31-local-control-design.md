# One Winterflow: agent and standalone in one program

## Why

A server connected to Winterflow cloud can only be controlled through the cloud. When the cloud is unreachable, its apps, backups and ingress keep running, but nobody can restart an app, read its logs or fix its configuration. The cloud must not be a single point of failure for somebody's own server.

## Goals

- There is one program on a server, `winterflow`. It always runs the agent and the web UI together, and may be connected to Winterflow cloud. The UI is the same one everywhere.
- On a connected server, a user opens that UI from the server itself and manages it with the cloud up, down or unreachable, and without internet access.
- Signing in there needs no cloud account or OAuth provider: a recovery key, made earlier or on the server with a command, is enough.
- A local change is never silently overwritten by the cloud UI, nor the other way round.

Non-goals: disconnecting a server from the cloud while keeping its cloud-owned data; local editing of cloud-owned data on a connected server; passkeys; a trusted certificate for the local UI.

Anti-goals: an update that opens an admin page anybody can claim; a second writer of cloud-owned data.

## Approaches considered

1. **Merged binary (chosen).** Standalone's API and web UI run beside the agent and send commands to the same dispatcher; the cloud link is a second source of commands. One UI to maintain, editing included, and a later path for standalone users to the cloud. Most work, and every such server gets a login to protect.
2. **Rescue page.** A small page on the agent with status, logs and restart. Quicker, but a second UI, and no editing.
3. **Command line.** Smallest and safest, but does not suit people who chose a web UI.

It works because apps, revisions, domains, storages and settings belong to the agent's files; the cloud's database only indexes them, and a local database is one more index. Shared variables, templates, rollouts, alerts and users belong to the cloud, so the local side must not write them.

## Settled decisions

- One program called `winterflow` that runs the agent and standalone together, with the same UI.
- Sign-in on a connected server with recovery keys, made at any time in the cloud UI, and more with a command on the server.
- The local UI and its sign-in are on by default, whether or not the server has a key. The setting for its port also turns it off.
- Which addresses it can be reached from, private or public, is the operator's decision. Winterflow does not filter by address.

Everything below follows from these.

## Recovery keys

- A key is `WFR-` plus 24 Crockford base32 characters (120 random bits) in groups of four. Input ignores case, spaces and dashes.
- A server has any number of keys, at most 20. Keys are per server: one typed into a compromised server must not open another.
- **Agent is the owner.** `{AGENT_DATA_DIR}/recovery-keys.json` (0600) holds per key: id, label, SHA-256 of the key, who made it (the cloud user's email, or `cli`), created time, and when it was used. A key also carries its maker's user id; one made in the local UI inherits both from the key that signed in, and removing a member goes by that id, never by the address. Key plaintext is never stored. The random length makes a slow hash unnecessary.
- **Cloud UI:** Settings -> Server -> "Recovery keys" lists them (never the key itself), adds and deletes. The browser generates the key, shows it once with Copy, Download and "I saved it", and sends only the hash. Shown with it: the address to open and the local certificate's SHA-256 fingerprint. A connected server without a key shows a reminder there and on the server's page.
- **Sign-in page** of a connected server: one field for the key. While the server has no usable key it says how to get one: in the cloud UI, or with the command.
- **Commands:** `recovery.list`, `recovery.create` (id, label, hash), `recovery.delete`, agent-bound like the others, behind the server-ownership check and an agent feature `recovery_keys`. The API stores nothing but what the request log already holds; hashes are not logged.
- **On the server:** `sudo winterflow recovery-key` (`winterflow-agent` on a server that has only the agent, by its full path; the UI shows the command that works on that server) makes a normal key and prints it with the address. `recovery-key list` and `recovery-key delete <id>` too. It works with the agent stopped. Every reader and writer, the agent included, takes a lock on a separate file beside it (`recovery-keys.lock`, never replaced), reads the file again under that lock, and changes it by atomic replace, keeping the service user as owner.
- **A key works once.** Signing in marks it used, and a used key opens nothing. The exception is the server's last usable key: it keeps working until another key exists, then counts as used, so nobody locks themselves out by closing a tab. After sign-in the local UI says how many are left and offers to make another.
- **Signing in is one step under that lock:** read, check, mark used, create the session. A crash in between can waste a key but never lets one open two sessions; the last usable key is the exception and may open several. A session carries an id the agent made for that key (never the one the caller chose), and every request checks that the key is still in the file, so a deleted key ends its sessions at once, also when the delete races a sign-in. Only an event stream that is already open goes on, for up to 60 s, when it checks its session again.
- Used keys stay listed until the sessions they opened have ended, and do not count towards the 20. Deleting a key, used or not, ends its sessions; this is how a session is revoked from the cloud or the command line. Removing a member from the organization offers to delete the keys they made on its servers.
- Re-enrolling a server (`--reenroll`) removes its keys and its local database, sessions included, before the new enrollment takes effect: the server may now belong to somebody else. New keys are made in the cloud UI or with the command.
- **Re-enrolling keeps `agent.key`.** Today it makes a new one, and every secret stored on the server (app secrets, registry and storage passwords) can no longer be read. From now on the installer leaves the key where it is and `connect` asks for a certificate for it. `connect` refuses to make a new key while the data folder holds apps, registries or storages and the key is gone; `--new-key` does it anyway, after saying what will be lost and asking.
- On a connected server a session cookie opened by a recovery key is the only credential: no registration, password or OAuth sign-in, and no Bearer or Basic tokens. So an always-open page has nothing to claim. A server not connected to the cloud signs in as standalone does today.

## Reaching the local UI

- On by default, key or not. The operator chooses where with `WEB_LISTEN_ADDR` and `WEB_PORT`; the installer takes both as options and prints the resulting address. The default is all interfaces, as standalone has today, so on a VPS without a firewall the sign-in page is public. The installer says so when the machine has a public address, and so do the release notes, since rerunning the installer is what brings the page to an existing server.
- A connected server serves HTTPS, by default on port 7443, with a self-signed certificate made for this alone (`console.key`, `console.crt`), never `agent.key`. The certificate is valid for 820 days, since Apple refuses one valid for more than 825, in some browsers on a page one can't click through, and is renewed with the same key 30 days before its end, without a restart. So the fingerprint changes about every two years. Browsers warn once; the fingerprint shown with the key lets a careful user compare. `WEB_TLS=off` serves plain HTTP for an operator who puts a proxy in front. A server not connected keeps the port and plain HTTP it has today, so existing proxies go on working.
- **One setting for port and switch:** `WEB_PORT` in the env file, read at start. A number is the port; unset means the default (7443 on a connected server, 8080 otherwise, as the installer writes today); `0` turns the local UI off. Anything else is reported as a settings problem and the default is used. With `0` nothing listens, neither UI nor API, and no local database is opened; the agent, the apps and the cloud connection run as before, at the memory cost of today's agent. It is env only, so neither the cloud nor the UI can switch it. Recovery keys are kept and work again once it is back on; `winterflow recovery-key` and the cloud's Recovery keys page say that the local UI is off. On a server not connected to the cloud it leaves no way to manage the apps, so the start logs a warning, and goes on.
- **Renamed variables:** `API_PORT` becomes `WEB_PORT` and `API_LISTEN_ADDR` becomes `WEB_LISTEN_ADDR`, next to `WEB_URL`, for the control plane's `winterflow-api` too. The old names keep working: the new one wins when both are set, with a warning when they differ. The installers rename the lines on a rerun, and an install pinned to an older version writes both, as for the `JWT_SECRET` rename.
- On a connected server nothing about the local UI can stop the agent. A taken port, a database that does not open, a failed migration or a full disk is a settings problem (`console.running`), and the agent, its jobs and the cloud connection go on.
- What protects the page is the key's length, the per-address sign-in limit, the session cookie (it ends 30 days after its last use and 90 days after the sign-in at the latest, as in standalone; Secure whenever the UI serves HTTPS, whatever `WEB_URL` says; with `WEB_TLS=off` when the proxy on loopback says https), the `X-Winterflow-Request` rule and no cross-origin access. Forwarding headers count only from loopback, as today.

## How it runs

- **One program.** `winterflow serve` runs the agent runtime, the API and the UI in one process, connected or not. `winterflow connect` enrolls (`enroll` stays as its other name), `winterflow recovery-key` manages keys. The control plane's `winterflow-api` and `winterflow-hub` stay as they are.
- **Connected or not is written down, never guessed.** `CLOUD_CONNECTED=true` in the env file says so; the installer and `connect` write it. A program started as `winterflow-agent`, or a data folder holding `hub.json`, is connected too. A connected server whose certificate is missing or damaged stays connected: the local UI takes recovery keys only and the cloud link reports why it is down. It never turns into an unclaimed standalone.
- **Existing servers** move to the new program by rerunning the installer or through ship. The update button cannot replace a program the installer put in `/usr/local/bin`, today or after this work. Started as `winterflow-agent` without arguments the program behaves as a connected `serve` with that install's paths, and `agent-<os>-<arch>` stays among the release files, so older installers and ship keep working.
- **Installer.** Rerunning it moves an agent install to the `winterflow` name and unit: it keeps the data and certificate folders where they are, stops the old unit before starting the new one, and puts the old one back when the new one does not start. When a standalone and an agent are both installed on one machine it changes nothing and says so.
- **Shared runtime.** The wiring duplicated in `cmd/agent/main.go` and `bootstrap/standalone.go` (orchestrator, settings, ingress, exec, reloads, backups, metrics, processes, pollers, one status reporter) becomes one constructor.
- **Local database.** On a connected server it is its own file, `console.sqlite`, never a standalone's database: a disposable index of the agent's files plus sessions and metric samples. Deleting it signs people out and drops local charts, nothing else. One that is corrupt is set aside and made again, once per start. A standalone's database is never reset.
- **Same server id.** The local side registers the server under the id it was enrolled with: `AGENT_ID`, which the agent's installer writes to the env file, else the one in the certificate, else `server_id` in `hub.json`, which every enrollment writes just before the certificate and every later write of the file keeps. Recovery keys belong to the certificate's id, else `AGENT_ID`, else `hub.json`'s. No second identity or key is made, and the public key for secrets comes from `agent.key` itself, so both survive a lost certificate. A connected server with none of them (one connected before `hub.json` had the id, without an `AGENT_ID` line) reports `console.running` and has no local UI until it is enrolled again.
- **Events** (status, settings, runs, metrics) go to both the cloud stream and the local bus. Each has its own bounded queue; a slow or absent receiver never delays the other. Command replies go only to the side that asked.
- **Changes made on the other side.** The agent counts its changes to apps, domains and storages as a revision (an epoch per start that only grows, and a number), which rides on every status report; a change sends a report at once. A side whose lists are from another revision reads them again, one read at a time per server, and a lost report is made up for by the next one. This also covers connecting, where today the app list is read only when a page asks.
- **An incomplete list hides nothing.** Today a missing apps folder reads as "no apps" and an app with an unreadable config is left out, and the API then hides those apps and later deletes their history. The agent answers an error for the first and names the apps it could not read, which the API keeps, their domains too; a control plane that does not know this gets an error instead of a partial list. A mark made once beside the agent's certificate and in the apps folder tells a new server from one whose disk is not mounted (with the certificate on that disk too, the agent has nothing to connect with): with the first mark there, an apps folder that is missing, or empty and unmarked, is an error and is not made again at start. The API stores the revision its lists came from, and every report is compared with it, so a list read late, by another API process too, is dropped or put right by the next report.
- **Removed from the cloud.** An agent the hub refuses no longer exits 78: it stops dialing, and the apps and the local UI go on, which the UI says. Enrolling again works as today.

## What works locally on a connected server

The same UI, limited by who owns the data. The server enforces the limits; the UI follows them from a run-time flag, not `VITE_APP_MODE`, and shows whether the cloud is connected.

- **Works:** everything the agent owns. Apps (create, edit, start, stop, restart, update, rename, roll back, delete), logs, app commands and their history, domains, storages, backups and restores, registries, networks, volumes, processes, agent settings, metrics charts.
- **Read-only:** shared variables, from the agent's snapshot, secrets by name only.
- **Not available:** templates and "Upgrade all", the catalog, alerts and notification channels, members and accounts, the Cloudflare connection, MCP. Their pages say they are managed in the cloud; their routes refuse. So do the list of backups left by apps that are not on the server and their deletion: only the cloud knows whether such an app is on another server or hidden while its disk is missing.
- **Apps made from a template** (the `instance` marker in their config): start, stop, restart, logs, commands and backups work. Editing, renaming, rolling back and deleting are refused, since the cloud's record of the instance would no longer match. So is an update, which changes what is deployed.
- **Apps published through a Cloudflare tunnel:** can be edited as long as their tunnel addresses stay as they are. Changing an address, rolling back and deleting are refused ("Change this in Winterflow cloud"), since the claims and DNS records live there.
- **Where it is enforced:** the agent knows which commands came from its own UI. It compares addresses and looks for the template marker itself, under the app's operation lock, and refuses the cloud-owned commands from there whatever the local API let through. The local API leaves the check of tunnel addresses to it.
- **Never started locally:** shared-variable sync, rollouts, catalog, alert evaluation. The first is a safety rule: the API raises its revision past an agent that is ahead and pushes its own set, so a local sync would erase the cloud's variables.

## Connecting a server that is already in use

`winterflow connect` on a standalone with data is the last step, and refuses until then. It keeps `agent.key` (which decrypts the stored app secrets) and asks for a certificate for that key. Apps, domains, storages, backups and settings stay where they are, in the agent's files. Before connecting it lists what will not move by itself (shared variables, templates, alerts, members) and asks; shared variables are offered for import into the cloud, and the agent, which writes this down before its first connection, refuses every replacement of its snapshot until the cloud has confirmed the import or the user has given the variables up. Against a control plane that cannot import them only the second is offered. Local accounts stop working once connected; recovery keys take over.

## Editing safely from two places

- `app.get` also returns `base`: a digest of what the editor edits (config without its backup settings and allocated ports, files, variables, stored secrets), read in one step under the app's file lock. It is not the git commit, because the source poller and backup updates also commit.
- `app.save` and `app.rename` may carry `base`; a rename answers the new one. The agent compares it right after it takes the app's operation lock, which every writer of the app holds, and before it touches anything, a git source included. It refuses a mismatch: "This app was changed meanwhile. Reload and try again." The editor then keeps the user's text and offers to reload.
- **Retries.** A save commits before it deploys, so a failed deploy (or a lost answer) leaves the app changed. Each save has its own random `save_id` and names the same editor's earlier ones since it read the app (`after`), whatever became of them. The agent remembers the id, resulting digest and `after` of the app's last save. A save with an old `base` is accepted only when `after` names that last save and the app is still exactly as it left it, and a save the last one names as earlier is refused, so a delayed older request never overwrites a newer one. MCP reads the app again instead. Creating an app has no `base`; the form picks the new app's id, so sending a create again after a lost answer never makes a second app. A late edit of an app that was deleted is refused and does not bring it back.
- **Required, not optional.** When the server's agent has the feature `app_base`, the API refuses an edit of an existing app without a `base` (an old browser tab: "Reload the page and try again."). Template upgrades and other saves the API makes itself are exempt: they re-render apps that cannot be edited locally. A control plane that predates this sends none: once an app has been changed in the local UI, the agent refuses such saves of it from then on and says to update the control plane; other apps are saved as today.
- **Tunnel addresses of a refused save.** The cloud claims a new address before it sends the save. A new claim that never reaches the server ends after its grace period, as for any failed save; the addresses a save leaves out lose theirs only when the save went through, no longer before it is sent.
- **Git-sourced apps without internet.** When the fetch fails and the save leaves the repository and branch unchanged, the save goes on with the commit already on the server and answers a warning. This applies to every save, not only the local UI's. A changed repository or branch still needs the fetch.
- Commits made from the local UI of a connected server say so in the app's history. Start, stop and restart go to the agent's log.
- Storage saves and the `exec` settings have no such check today: the last save wins. Known limit.
- Two people acting at once are ordered by the existing per-app operation lock.

## Order of work

Each is a pull request that can ship alone.

1. One shared agent runtime, no behaviour change; the renamed variables.
2. `base` on app reads and saves, in the cloud UI, standalone and MCP; the revision of the agent's lists, and complete lists only.
3. One program: one command line with `serve`, `connect`/`enroll`, `backup` and the old no-argument start, built for both release names. `--reenroll` keeps the key, in the installer too. The connected mode still has no local UI.
4. Recovery keys and the local UI on connected servers: keys on the agent, in the cloud UI and on the command line, sign-in, event fan-out, the limits above, surviving removal from the cloud.
5. Installers: the `winterflow` name and unit everywhere, moving existing agents.
6. Connecting a standalone that is already in use. Planned on its own once 1 to 5 are in.

## Checks that matter

- With the local database empty, the cloud's shared variables on the agent stay unchanged.
- An agent updated without a key shows the sign-in page, and nothing on it, nor any route, lets a visitor in or create an account.
- With `WEB_PORT=0` no port is opened for the UI and no local database is made, and the cloud controls the server as before.
- `WEB_LISTEN_ADDR` and `WEB_PORT`, and the old names alone, are honoured after an update, an installer rerun and a restart; a pinned older version installed over it still finds its port.
- The last usable key keeps working until another exists; any other key opens one session only; deleting a used key ends its session; two simultaneous sign-ins with a key that is not the last give one session; a sign-in racing the key's deletion leaves no working session.
- A save from a stale editor is refused in both directions; a source poll between read and save does not cause a refusal.
- A save whose deploy failed can be corrected and saved again from the same editor; another editor's stale save is still refused.
- An app created, renamed or deleted locally shows up correctly in the cloud UI, both while connected and after a reconnect.
- Each refused action on template and tunnel apps is refused by the server, not only hidden.
- After re-enrolling, old keys and local sessions open nothing, and the apps' stored secrets still work.
- On a connected server, with its certificate missing too: no account can be made, and a personal access token or password opens nothing.
- A corrupt `console.sqlite`, a full disk and a taken port each leave the agent connected and its jobs running.
- A missing apps folder or one unreadable app config hides no app in the cloud, after a restart too.
- Hub unreachable, and no internet at all: sign in, restart, edit, deploy an image already present.
- An existing agent reconnects after the installer's rerun and after a ship update, each with its real unit; an existing standalone updates with no visible change; a failed move puts the old unit back.
- Idle memory and CPU on a small ARM board. Every connected server with the UI on now pays for it: a rough empty run on x86 showed 62 MB for standalone and 47 MB for the agent.

## Left to the builder

File layout, names of internal types, the exact digest encoding, wording not quoted here, and where in the server pages the reminder sits.

## Later

More cloud-owned features locally, passkeys for cloud sign-in, disconnecting from the cloud with an export of cloud-owned data.
