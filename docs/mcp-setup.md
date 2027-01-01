# Connect Claude or Codex to Winterflow (MCP)

Winterflow serves an [MCP](https://modelcontextprotocol.io) endpoint at
`<your Winterflow URL>/mcp`, in standalone and in the distributed API. An
agent connected to it can list your servers and apps, write and save compose
apps, start, stop and roll them back, read their status and logs, and manage
the server's registered domains: the deploy loop you would otherwise click
through in the UI.

There are two ways to connect: sign in through the browser (OAuth, nothing to
copy), or send a personal access token.

## Prerequisites

- For the browser sign-in, `WEB_URL` must be the public https origin of your
  instance, with no path (for example `https://winterflow.example.com`; a URL
  with a path such as `https://example.com/winterflow` does not work, because
  discovery and the sign-in endpoints are served from the root). Plain
  `http://` is accepted only for `localhost`, `127.0.0.1` and `[::1]`. With
  any other `WEB_URL` the sign-in is off and `/mcp` accepts personal access
  tokens (and the browser session) only.
- Behind a reverse proxy or a tunnel, pass `/mcp`, `/.well-known/*` and
  `/oauth/*` through to Winterflow, not only `/api`.
- Claude on the web, desktop and mobile connects from Anthropic's servers, so
  the instance must be reachable from the internet. Claude Code and Codex run
  on your computer and only need to reach the URL from there.

## Claude Code

With the browser sign-in:

```bash
claude mcp add --transport http winterflow https://<your Winterflow URL>/mcp
```

Then run `/mcp` inside Claude Code, pick `winterflow` and choose
Authenticate. The browser opens Winterflow's approval page; sign in if you
are not already and press Allow.

With a personal access token (create one in Settings → API tokens; it starts
with `wfp_`):

```bash
claude mcp add --transport http winterflow https://<your Winterflow URL>/mcp \
  --header "Authorization: Bearer wfp_..."
```

## Claude (claude.ai, desktop, mobile)

1. Settings, Connectors, Add custom connector.
2. Enter `https://<your Winterflow URL>/mcp` and add it.
3. Connect: the browser opens Winterflow. Sign in, check the app name and
   where it will send you back, and press Allow.

## Codex

With the browser sign-in:

```bash
codex mcp add winterflow --url https://<your Winterflow URL>/mcp
codex mcp login winterflow
```

With a personal access token, in `~/.codex/config.toml`:

```toml
[mcp_servers.winterflow]
url = "https://<your Winterflow URL>/mcp"
bearer_token_env_var = "WINTERFLOW_TOKEN"
```

and `export WINTERFLOW_TOKEN=wfp_...` in the shell Codex runs from. Flags and
keys can change between Codex releases; `codex mcp add --help` shows the
current ones.

## What approving gives the app

The consent page names the app and the host it sends you back to, and says
what it gets: full access to your organization's servers and apps, the same
as you have in the UI. The app never sees your password, and its token works
only on `/mcp`, not on the rest of the API.

The access token lasts one hour and the app renews it with a refresh token
that changes on every use. A connection expires 90 days after its last
refresh, and the app then asks you to sign in again.

Secret values never pass through MCP: the agent sends a secret variable only
as `<encrypted>` (keep the stored value) and asks you for new ones through a
secret request link, which you open in Winterflow while signed in.

A secret request has a purpose: `save` (the default) for an app's secret
variables, used by `save_app`, or `run` for one run of a command in an app,
used by `run_app_command`. A request for a run names its app and may also
ask for a declared command's secret parameters (lower-case names). Each
request is used once, and only for its purpose, so a one-off password is
never saved into an app; the page you fill in says which it is.

The link is built on `WEB_URL`. When `WEB_URL` is empty or on loopback (the
standalone installer's default `http://localhost:<port>`, which opens
nothing on your laptop), it is built on the address the MCP client reached
Winterflow at instead: the request's `Host` header, with `https` when the
connection was TLS or when a proxy on the same machine (a loopback peer, the
same rule as the client address) sends `X-Forwarded-Proto: https`, else
`http`. So a client connected to `http://homelab:8080/mcp` gets
`http://homelab:8080/secrets/...`. Behind a proxy, pass the original `Host`
through (Caddy does by default). Any other `WEB_URL` is used as it is.

## Changing an app

`save_app` sends an app's full state, so a change starts with `get_app`. Its
answer has a `base`, which goes back with `save_app` (and with `rename_app`):
when somebody changed the app since it was read, on the server or in the UI,
the save is refused and nothing is changed. Every save changes the base, so
the client calls `get_app` again before the next one, and after a failed save
too. A new app needs no base. A server whose agent is older does not compare.

## Running commands in an app

An agent that serves app commands (older agents answer "update the
server's agent to use this") lets the MCP client run a command inside one
of an app's running containers. The agent must reach Docker on a local unix
socket (see `.env.example`); otherwise the tools answer why they cannot run.

- `list_app_commands`: the commands the app declares under
  `x-winterflow.commands`, the server's run limits and how many runs are
  live on the app and on the server.
- `run_app_command`: a declared command with its `params`, or any command
  line as `service` + `argv` (with optional `user`, `workdir` and
  `variables`, which a declared command does not take; no shell is
  involved). `variables` are plain environment variables of the run, and
  `{NAME}` in `argv` is replaced by the value. Secrets come only through
  `secrets_from`, a submitted request with purpose `run`: for a command line
  they become secret environment variables, for a declared command its
  secret parameters (the agent refuses a secret parameter given in
  `params`). The request is released when the run is refused before it was
  sent, and used from just before sending: a start the agent refused has
  used it, and the answer says a new link is needed. A retry with the same
  `run_id` and `secrets_from` follows a run that already started without
  using the request again. Variables and secrets need an up-to-date agent
  on the server; an older one answers "update the server's agent to use
  this". A secret put into `argv` as `{NAME}` shows in the server's process
  list while the command runs; where the tool reads an environment
  variable, that is safer. It starts the run,
  then follows it for the rest of the 50 seconds and answers once there is
  output or the run has ended. When the start's outcome is unknown (an error
  after the request was sent, or `running` with a `request_id`), the answer
  carries the `run_id`: check it with `list_app_command_runs` or
  `get_app_command_run` and pass the same `run_id` when trying again, which
  starts nothing new. A start the agent refused never ran; try again
  without `run_id`.
- `get_app_command_run`: the run and its output from `offset`, waiting up
  to 50 seconds for new output or the end. Continue from `next_offset`, never
  from the length of the output text (offsets count raw bytes). A reader is
  done when the run has ended and `next_offset` equals `run.output_bytes`.
- `stop_app_command_run`: SIGTERM, then SIGKILL after 10 seconds; it answers
  the run once Docker says the process is over, else an error that the
  command is still running (or, when the server is busy stopping other
  commands, that it was not stopped yet: try again). The agent may take a
  few minutes over a stop while the tool waits 50 seconds, so it can also
  answer `running` with a `request_id`: wait for the outcome with
  `get_command_result`, or read the run with `get_app_command_run`.
- `list_app_command_runs`: the app's kept runs, newest first, without output.

Every run record in these answers is cut as the agent's lists cut it: the
command line to 512 bytes in all (`argv_truncated`), each variable's value
to 256 bytes and all values to 2048 bytes. Secrets are listed by name only.

The output is passed on raw, as the command wrote it: whatever secrets the
app prints reach the MCP client. Only the server's agent keeps it (with
the newest 20 ended runs per app), never the Winterflow database; each run
records who started it (`mcp:` and the OAuth app's or the token's name,
else `mcp:session`, plus the signed-in user's email).

Winterflow keeps a history of the runs, from MCP and from the UI alike
(a start that never ran is left out, and a server needs an up-to-date
agent for it):
the command line, the plain variables with their values, secrets by name
only, the status, the exit code and who started it, never the output. It
keeps the newest 1,000 ended runs of each app and deletes them with the
app. You see it in the app's Commands tab and on the Runs page, also while
the server is offline.

## Revoking

Settings → Connected apps lists every app you approved, with when it was
connected and last used. Disconnect signs it out at once: its next call is
refused and it has to be approved again. A personal access token is deleted
in Settings → API tokens. Removing a member from the organization, or deleting
the account, ends all of their sessions, tokens and connected apps.

## Limits

Each user may make about 10 calls a second to `/mcp` (bursts of 30); past
that the answer is 429. Calls without a valid credential share the per-IP
limit of the sign-in routes.

A tool that runs a command on a server (saving an app, reading its logs)
waits up to 50 seconds for the result, so the call stays below the idle
timeout of tunnels and proxies. A command still running then answers
`{"status": "running", "request_id": ...}`; the agent calls
`get_command_result` with that id to wait for it again.

## Troubleshooting

- The client says the server does not support authorization, or never opens
  a browser: check that `WEB_URL` is the exact address the client uses
  (https, no path, same host) and that
  `https://<your Winterflow URL>/.well-known/oauth-authorization-server`
  returns JSON. A personal access token works without any of this.
- 401 with a token: the token was deleted, expired, or (for an OAuth token)
  the app was disconnected or `WEB_URL` changed. Sign in again or create a new
  token.
