# werbot CLI

`werbot login` signs the CLI in to a server. Afterwards `werbot ssh`, `werbot ssh-config` and `werbot connect` use a short-lived SSH certificate instead of a key you register by hand.

## Log in

```sh
werbot login --server https://werbot.example.com
```

The CLI opens the browser (the authorization code flow with PKCE and a redirect to `127.0.0.1`). The browser shows a consent page; approve it. On success the CLI prints `Logged in to <server> as <login>; certificate valid until <time>`. If the browser cannot be opened the URL is printed.

- `--device` uses the device flow (RFC 8628) for a machine without a browser: the CLI prints a code and a URL to open on another device.
- `--org <name|id>` signs in to one of your organizations: the consent page opens that organization and refuses another one with `organization mismatch` (the request stays usable). An id matches only an id (any spelling of a UUID); anything else matches the name, in any case. When the browser is in another of your organizations, the page names the organization, and **Approve** switches the browser to it first and then signs the CLI in there; the browser stays in that organization. When you are not a member of it, or the browser session is [restricted](organizations.md#accounts-shared-by-several-organizations) to its organization, the page says so and has no **Approve**; the request expires. See [Organizations](#organizations).
- The server comes from `--server`, else `WERBOT_SERVER`, else the server of the last login. When none is set and stdin is a terminal, the command asks `Server URL [<last>]: ` on stderr (`Server URL: ` without a last login); an empty answer keeps the last server. Without a server the command fails with `--server is required`.
- Use an `https://` server URL in production. Over `http://` the tokens travel in clear text ([security.md](security.md#cli-sessions-and-user-certificates)).

## Profiles

Profiles live in `WERBOT_HOME` (default `~/.werbot`, Windows `%USERPROFILE%\.werbot`), one directory per server:

| File | Content |
|---|---|
| `profile.json` | server, login, access and refresh token |
| `id_ed25519`, `id_ed25519-cert.pub` | the CLI key and its user certificate |
| `known_hosts` | host keys of the gateways, written by `ssh`, `ssh-config` and `connect` |
| `current` (in the home) | the server of the last login |

Files are `0600`, directories `0700` ([security.md](security.md#cli-sessions-and-user-certificates)). Set `WERBOT_SERVER` to use another logged-in server for one command.

## Commands

| Command | Does |
|---|---|
| `werbot ls` | Table `NAME TYPE KINDS GATEWAY ACCESS` of the resources you can open (`ACCESS` `yes`) or request (`request`). `--json`: one JSON document `{"resources":[…]}` with `name`, `type`, `kinds`, `gateway`, `access`, `requestable` ([JSON output](#json-output)). |
| `werbot ssh <resource> [-- command...]` | Runs the system `ssh` with the profile key, certificate and `known_hosts` as `<login>+<resource>`. The exit code of `ssh` is the exit code of `werbot`. |
| `werbot ssh-config` | Prints an OpenSSH config block `Host <resource>.<server-host>` for each resource with the `terminal`, `exec` or `stream` kind, and refreshes the certificate and `known_hosts`. |
| `werbot connect <resource> ...` | As in [connect.md](connect.md), with the login, gateway, key and `known_hosts` taken from the profile. |
| `werbot proxy <target>` | Connects stdin and stdout to a gateway, for an OpenSSH `ProxyCommand` ([OpenSSH config](#openssh-config)). |
| `werbot request <resource>` | Asks for access and waits for the decision ([Access requests](#access-requests)). |
| `werbot requests` | Your access requests; `--to-approve` lists the pending requests you can decide. `--json`: one JSON document `{"requests":[…]}` ([JSON output](#json-output)). |
| `werbot approve <id>`, `werbot deny <id>` | Decide a request; `--comment` adds a note for the requester. |
| `werbot status` | Server, user, organization, token expiry and certificate; renews a certificate close to expiry. `--json`: one JSON document ([JSON output](#json-output)). `--all`: every saved human profile, checked online without renewing certificates; a table `SERVER LOGIN TOKEN EXPIRES CERTIFICATE STATE`, or with `--json` `{"profiles":[…]}`. |
| `werbot org list` | Table `ID NAME ROLE` of your organizations; `*` marks the one of the current profile. `--json`: one JSON document `{"organizations":[…],"restricted":false}` ([JSON output](#json-output)). |
| `werbot org switch <name\|id>` | Logs in again to another of your organizations ([Organizations](#organizations)). `--device` uses the device flow. |
| `werbot logout` | Revokes the session on the server and removes the profile. |
| `werbot mcp` | Serves MCP on stdio as an agent of your account ([AI agents](#ai-agents)). |
| `werbot agent run -- <cmd>` | Runs a program with `ssh` set up for an agent run ([AI agents](#ai-agents)). |
| `werbot agents` | Table `NAME STATUS MAX ACTIONS MAX DURATION MAX CONCURRENT ACTIVE RUNS` of your agents (owners and admins: all). |
| `werbot agents profile create`, `list`, `revoke` | Manage agent profiles ([AI agents](#ai-agents)). |
| `werbot host enroll`, `renew`, `status` | Run on an SSH host as root: enroll it and renew its host certificate ([SSH hosts](#ssh-hosts)). |

`ssh`, `ssh-config` and `connect` use only the resources you can open. `werbot ssh` to a resource you can only request fails with `resource <r> is not accessible; run werbot request <r>`.

A resource without a gateway address fails with `gateway address for <resource> is not set; ask an admin to set it on the Gateways page` ([gateway.md](gateway.md#ssh-address)).

## Organizations

A profile works in one organization. A person who belongs to several ([organizations.md](organizations.md)) lists them and switches with the CLI:

```console
$ werbot org list
   ID                                    NAME    ROLE
*  019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d  Acme    owner
   019a3c4e-8e20-7b3c-8d4e-6f7a8b9c0d1e  Beta    member
$ werbot org switch Beta
```

- `org switch` asks the server for your organizations, picks the one you named (an id, or a name in any case; a name that two of your organizations share is refused with `organization name "<x>" is ambiguous, use the id`) and runs a new login that names its id, as `werbot login --org` does. When the new login succeeds the profile of the server becomes the profile of the new organization, the previous refresh token is revoked and the next command issues a new certificate. If the login fails or is canceled, the previous profile keeps working.
- A name that is not in the list fails with `not a member of organization "<x>"`. Naming the organization you are in prints `Already in organization "<x>"` and does nothing.
- The browser applies the sign-in rules of the target organization: a required identity provider and a required second factor.
- `login --org` refuses a value over 128 bytes or with control characters before anything is sent, so an organization whose name is longer than 128 bytes is chosen there by its id (`org switch` sends the id itself, whatever the name). A name that looks like an id is chosen by its id in both; `werbot org list` prints the ids. If the server signs in to another organization than the one asked for, the login fails, the new token is revoked and the old profile stays.
- After a switch, run `werbot ssh-config` again: the block in your SSH config lists the resources of the previous organization, and its certificate is issued at the next `werbot` command. A `werbot connect` that started before the switch does not move to the new organization: when it has to reconnect and renew its certificate it ends with `the saved profile now belongs to another organization or user (a login ran meanwhile); start the command again`. A running `werbot mcp` keeps the run it already started; start it again to work in the new organization.
- `org list` prints a character that a terminal would act on or hide (tab, newline, escape, direction marks) in a name as `?`; `--json` keeps the name exact.
- A session opened through an identity provider that does not speak for your email domain stays in its organization ([organizations.md](organizations.md)). `org list` then shows that one organization and prints `This session is restricted to its organization; run werbot login --org <name|id> to open another.` on stderr; `org switch` to another organization fails with `not a member of organization` and the same advice, and `werbot login --org <name|id>` opens it through a new browser login.

## Access requests

Resources marked `request` in `werbot ls` need an approved request first ([jit.md](jit.md)).

```console
$ werbot request db --for 2h --reason "deploy 1.4"
Request 019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d is waiting for approval: https://werbot.example.com/requests?id=019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d
Access to db granted until 2026-11-20T16:30:00Z
```

- `--for` is the grant length (`30m`, `2h`); without it the organization default applies. A longer duration than the policy or the organization allows is refused.
- `--reason` is required when the policy asks for one. In a terminal, `werbot request` asks `Reason:` on stderr when the server refuses an empty reason; an empty answer ends with the server's error.
- A resource without a matching approval policy fails with `resource <r> is not requestable`.
- `--ticket KEY` names the ITSM ticket the access is for: a Jira issue key (`OPS-12`) or a ServiceNow number (`CHG0030001`). A malformed key fails with `invalid ticket key`. An Enterprise policy with `require_ticket` refuses a request without a valid ticket ([jit.md](jit.md#request-ticket)).
- `--break-glass` (needs `--reason`) gives emergency access at once, for at most 1 hour, with an email to every owner and admin and a review afterwards.
- The command checks the request every 5 seconds. Ctrl-C cancels the request and prints `Request <id> canceled`.
- An auto-approved or break-glass request prints only the grant line.

```console
$ werbot requests --to-approve
ID                                    STATUS   RESOURCE  REQUESTER  DURATION  EXPIRES               REASON
019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d  pending  db        bob        2h0m0s    2026-11-20T15:30:00Z  deploy 1.4
$ werbot approve 019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d --comment ok
Request 019a3c4e-7d1f-7a2b-9c3d-5e6f7a8b9c0d approved
```

`EXPIRES` of a pending request is its decision deadline; of an approved request, the end of the grant. Nobody can approve their own request.

Exit codes: `0` when access is granted, the request is canceled with Ctrl-C, or `approve`/`deny` succeeds; `1` with the message on any error, including `Request <id> was denied: <comment>` and `Request <id> expired`.

## Certificates

The server signs an SSH user certificate for the CLI key and the gateways accept it directly.

- A certificate is valid for 1 hour. `werbot ssh`, `ssh-config`, `connect` and `status` renew it when less than 10 minutes remain.
- When renewal fails, a certificate that is still valid is used as it is.
- If the clock of the computer differs from the server clock by more than 1 minute, renewal fails with a `clock skew` error: sync the system clock.

## OpenSSH config

```sh
werbot ssh-config >> ~/.ssh/config.d/werbot   # or Include it from ~/.ssh/config
ssh db.werbot.example.com
```

The block sets `User <login>+<resource>`, `IdentityFile`, `CertificateFile`, `UserKnownHostsFile` and `IdentitiesOnly yes`. The certificate in it is renewed by `werbot ssh`, `ssh-config`, `connect` and `status`, so run `werbot status` before a long-idle `ssh`. A resource without a gateway address gets a comment line. Resources that only have the `datagram` kind are skipped: use `werbot connect`.

A pool with only a WebSocket URL ([connect.md](connect.md#websocket)) is reached through `werbot proxy`:

```text
Host pg.werbot.example.com
  HostName pg
  HostKeyAlias [gw.example.com]:443
  ProxyCommand werbot proxy %h
  User alice+pg
  ...
```

`werbot proxy <target>` dials the gateway and copies stdin and stdout until either side ends:

- a resource name (the `HostName` above, `%h` in the `ProxyCommand`): the pool of that resource from the profile, SSH address first, then the WebSocket URL;
- `ws://…` or `wss://…`: that WebSocket URL; no profile is needed;
- anything else: `host[:port]` of the SSH port (port `2222` by default). It is looked up as a resource name first, so this form needs a profile too.

On Windows keep `werbot` in a directory whose path has no `%`: OpenSSH for Windows may run the `ProxyCommand` through `cmd.exe`, which expands `%NAME%`.

`HostKeyAlias` is the name the gateway host key has in the profile's `known_hosts`. `werbot ssh` adds the same `ProxyCommand` (with the absolute path of `werbot`) and `HostKeyAlias` for such a pool, and `werbot agent run` writes `ProxyCommand <werbot path> proxy <ws_url>` into the run's `ssh_config`, so the agent never uses your profile. The MFA prompt of `werbot ssh` keeps working through the proxy.

## CLI sessions

Every login is a CLI session. An organization sets its lifetime in Settings (idle timeout and maximum age). A user sees the sessions in Profile, CLI sessions and revokes one there; `logout` revokes the current one, and a new `login` to the same server revokes the previous one. A revoked session stops working at the next API request and the next gateway connection: commands fail with `session expired or revoked; run werbot login`. Open connections keep running; to end them, an owner or admin locks the CLI session on the Locks page ([jit.md](jit.md#revoking-a-cli-session)).

Refresh-token rotation and reuse detection: [security.md](security.md#cli-sessions-and-user-certificates).

## AI agents

The guide is [agents.md](agents.md).

```text
werbot mcp [--agent <name>] [--reason <text>]
werbot agent run [--agent <name>] [--reason <text>] [--resource <name>]... -- <cmd> [args]
werbot agents
werbot agents profile create <agent> --dir <path> [--ttl <duration>] [--label <text>]
werbot agents profile list [<agent>]
werbot agents profile revoke <id>
```

- `werbot mcp` starts a run of the agent on the first `tools/list` or tool call and ends it when stdin closes. `--agent` defaults to the MCP client name. It exits `0` at the end of stdin and `1` when no profile can be loaded; a refused token exchange is a tool error, not an exit.
- `werbot agent run` exits with the exit code of `<cmd>`, and `1` with the message when the run cannot start. `--agent` defaults to the command name; `--resource` (repeatable) limits the setup to those resources and opens local ports for `tcp` and `udp` ones.
- `werbot agents profile create` writes an agent profile into `--dir` (missing or empty, `0700`): another OS user or a container runs `WERBOT_HOME=<dir> werbot mcp`. It creates the agent if you have none of that name. `--ttl` is `1h` to `90d` (default: the organization's `cli_session_max`); `--label` defaults to the host name. `list` prints `ID AGENT LABEL CREATED LAST USED EXPIRES`; `revoke` takes an id from it.

Profile modes:

- **Shared**: with your own profile, `werbot mcp` and `werbot agent run` print `warning: the agent runs as your OS user and can read your werbot profile in <home>; isolate it with "werbot agents profile create"`. The agent can read your tokens and key ([agents.md](agents.md#shared-the-sponsors-profile)).
- **Isolated**: with an agent profile (`WERBOT_HOME` pointing at its directory) only `mcp`, `agent run`, `status` and `logout` work; other commands fail with `this is an agent profile: only werbot mcp, werbot agent run, werbot status and werbot logout use it`. `--agent` must be the profile's agent or empty.

## SSH hosts

`werbot host` runs on an SSH target, not on your computer: it needs no login and no profile. The guide is [ssh-ca.md](ssh-ca.md#enroll-a-host).

```text
werbot host enroll --token-file <path|-> [--server <url>] [--principal <name>]... [--register --name <resource> --login <login> [--label k=v]... [--pool <id>]] [--sshd-config <path>] [--no-restart]
werbot host renew
werbot host status
```

- `--server` defaults to `WERBOT_SERVER`; it must be `https://` (`http://` only for a loopback host), else `--server must use https`.
- `--token-file` is required: a file with the join token, or `-` for stdin. There is no flag for the token itself, so it never shows up in `ps` or the shell history.
- `--principal` (repeatable) replaces the detected FQDN, hostname and addresses.
- `--name`, `--login`, `--label` and `--pool` need `--register`; `--register` needs `--name` and `--login`.
- `--sshd-config` (default `/etc/ssh/sshd_config`) must be an absolute path. `--no-restart` prints `reload sshd to apply` instead of reloading sshd.
- `renew` and `status` read `/etc/ssh/werbot/host.json`; without it they fail with `not enrolled: …`.

Exit codes: `0` on success; `1` with the message on any error. `status` also exits `1` when the certificate expired or ends within 7 days (`certificate expires in <d>`). On another OS or without root every subcommand fails with `host <sub> is supported on linux only` or `werbot host must run as root`.

## JSON output

`werbot ls --json` prints one JSON document and a newline to stdout:

```json
{"resources":[{"name":"pg","type":"postgres","kinds":["stream"],"gateway":"gw.example.com:2222","access":"yes","requestable":false}]}
```

`access` is `yes` for a resource you can open, else `request`. `gateway` is the SSH address, or the WebSocket URL for a WebSocket-only pool. An empty list prints `{"resources":[]}`.

`werbot requests [--to-approve] --json` prints:

```json
{"requests":[{"id":"019a…","kind":"access","status":"pending","resource":"pg","requester":"bob","reason":"deploy","duration_seconds":7200,"expires_at":"2026-12-04T12:00:00Z"}]}
```

`duration_seconds` is whole seconds. `expires_at` (RFC 3339, UTC) is the decision deadline of a pending request or the grant end of an approved access request, and is omitted otherwise. An empty list prints `{"requests":[]}`.

`werbot status --json` prints:

```json
{"server":"https://werbot.example.com","login":"alice","organization":"acme","token_expires":"2026-12-04T12:00:00Z","certificate_expires":"2026-12-04T11:00:00Z","state":"ok"}
```

`certificate_expires` is omitted without a saved certificate. For an agent profile `agent` is set, `organization` is omitted and no API call is made. As in the text output, a certificate renewal error is returned (exit code 1) after the document is printed.

`werbot status --all --json` prints one entry per saved human profile, sorted by `server`; agent profiles are skipped:

```json
{"profiles":[{"server":"https://a.example.com","login":"alice","organization":"acme","token_expires":"2026-12-04T12:00:00Z","certificate_expires":"2026-12-04T11:00:00Z","state":"ok"},{"server":"https://b.example.com","login":"alice","token_expires":"2026-12-04T12:00:00Z","state":"expired"},{"server":"https://c.example.com","login":"alice","token_expires":"2026-12-04T12:00:00Z","state":"error","error":"…"}]}
```

`state` is `ok`, `expired` (the session is revoked or expired: run `werbot login --server <url>`) or `error` (any other failure, text in `error`). `organization` is set only when `state` is `ok`. A profile whose server check fails is reported with state `error`; an unreadable profile file fails the command; no profiles print `{"profiles":[]}`.

`werbot org list --json` prints:

```json
{"organizations":[{"id":"019a…","name":"Acme","role":"owner","state":"active","current":true}],"restricted":false}
```

`role` is `owner`, `admin` or `member`. `state` is `active`; more values may be added. `current` marks the organization of the profile. `restricted` is `true` when the session cannot leave its organization; the explanation goes to stderr in both outputs.

## Windows

`werbot login`, `ls`, `status`, `ssh-config` and `connect` work on Windows. `werbot ssh` needs the OpenSSH client (`ssh.exe`) in `PATH`. `werbot agent run` writes the wrapper `bin\ssh.cmd`; a child that starts `ssh` without a `PATHEXT` lookup runs the system `ssh.exe` instead, and the Windows OpenSSH agent stays reachable to it ([agents.md](agents.md#werbot-agent-run)).
