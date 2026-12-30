# AI agents

Werbot lets an AI agent (Claude Code, Codex, Cursor or any MCP client) run commands on your resources without its own SSH key or password. The agent acts for a person, its **sponsor**, and can never do more than the sponsor may. On top of that it gets a read-only baseline, limits per run and a kill switch. This guide covers the model, `werbot mcp` (a remote endpoint: [mcp-remote.md](mcp-remote.md)), `werbot agent run`, the profile modes, policies for agents, limits, locks and the run timeline.

## Model

| Term | Meaning |
| --- | --- |
| Agent | A named identity of one sponsor (`claude`, `codex`), unique per sponsor. Kind `interactive`: it acts while a person works with it. Status `active` or `frozen`. |
| Sponsor | The member the agent acts for. An agent reaches only resources its sponsor reaches, and every decision is the sponsor's decision **and** the agent's decision. |
| Run | One session of an agent, from the first `tools/list` or tool call to the end of the client: `running`, `paused` or `ended`. It has its own token (1 hour), its own SSH key in memory and its own limits. |
| Tool call | One MCP call of the agent (`ssh_exec`, …), recorded with its arguments masked by key. |

A run starts when the CLI exchanges the sponsor's token for a run token (RFC 8693 token exchange, scope `agent:<name>`). The exchange creates the agent on first use. A run ends when the client exits (`client_exit`), when a person ends it (`ended_by_user`) or when it expires (`expired`, checked every minute). A run also ends when the CLI session it was opened from is revoked: the session of an MCP client ([mcp-remote.md](mcp-remote.md)), or the login or agent profile whose token was exchanged for the run. Every revoke path counts (CLI sessions list, agent profile revoke, logout, refresh token reuse, password change, a new email when its link is followed, IdP recheck, deprovision, agent freeze): `end_reason` is `cli_session_revoked`, the `agent.run.end` event names the revoke in `revoke_reason`, and its warm sessions close at once instead of after the idle timeout.

The run token calls only what an agent needs: a user certificate, the accessible resources, access requests of its run, its tool calls and its own run. It also opens the SSH relay of a gateway pool (`/v1/ssh/<pool id>`) while its run may act; an ended, paused or locked run and a frozen agent get `403`. Everything else, and every other route outside the API (recordings, OAuth), is refused with `not allowed for agent tokens` or `403`. An agent never approves, unlocks, changes limits or resumes a run.

Owners and admins see every agent and run on **AI agents**; a member sees their own.

## `werbot mcp`

`werbot mcp` is an MCP server on stdio. Log in once with [`werbot login`](cli.md#log-in), then add it to your MCP client:

```json
{
  "mcpServers": {
    "werbot": { "command": "werbot", "args": ["mcp", "--agent", "claude"] }
  }
}
```

- Claude Code: `claude mcp add werbot -- werbot mcp --agent claude`.
- Codex (`~/.codex/config.toml`): `[mcp_servers.werbot]` with `command = "werbot"` and `args = ["mcp", "--agent", "codex"]`.
- Cursor (`.cursor/mcp.json` or `~/.cursor/mcp.json`): the JSON above.

`--agent` names the agent; without it the agent is named after the MCP client (`claude-code`: lower case, other characters as `-`; `unknown` when the client sends no name). `--reason` is shown to approvers. stdout carries only JSON-RPC; logs go to stderr. The run starts on the first `tools/list` or tool call and ends when the client closes stdin. A failed token exchange is a tool error, not an exit.

### MCP Registry (Docker)

The MCP Registry entry ([`server.json`](../server.json), name `io.github.werbot/werbot`) runs `werbot mcp` from the image `ghcr.io/werbot/werbot` with Docker. The image runs `werbot-server` by default and also carries the `werbot` client; the entry overrides the entrypoint with `--entrypoint /werbot`. It mounts your profile directory into the container and needs `WERBOT_SERVER`. Two limits follow from running in a container:

- The image runs as uid 65532. It cannot read a profile of mode `0600` that belongs to another user, so mount a profile this uid owns (or use an [agent profile](#isolated-an-agent-profile) in a directory it owns).
- The gateway address in the profile is read from inside the container. `localhost:2222` there is the container, not your host: give the pool an address the container reaches (`UpdateGateway`, [gateway.md](gateway.md)). A pool reached through the [relay](gateway.md#relay) needs none.

### Tools

| Tool | Input | Output |
| --- | --- | --- |
| `list_resources` | none | Resources with `name`, `type`, `kinds`, `labels`, `allowed_classes`, `approval_classes`, `requestable`, and `http_request` where that tool works. A resource the sponsor cannot reach is never listed. |
| `ssh_exec` | `resource`, `command`, `timeout` (seconds, 1 to 600, default 60), `approval_id` (for the transcript only) | `status` (`ok`, `denied`, `error`, `pending_approval`), `exit_code`, `stdout`, `stderr`, `truncated`, `approval_id`, `approval_url`, `message` |
| `db_query` | `resource`, `query` (one statement), `max_rows` (0 to 100000; 0: the agent's limit, 1000 on Redis, MongoDB and Elasticsearch), `approval_id` (for the transcript only) | `status` (`ok`, `denied`, `pending_approval`), `columns`, `rows` (each value text or `null`), `row_count`, `truncated`, `approval_id`, `approval_url`, `message` |
| `http_request` | `resource`, `method`, `path`, `query`, `headers`, `body`, `role`, `approval_id` (for the transcript only) | `status` (`ok`, `denied`, `error`, `pending_approval`), `http_status`, `headers`, `body` or `body_base64`, `truncated`, `approval_id`, `approval_url`, `message`. Rules [below](#http_request) |
| `request_access` | `resource`, `duration` (Go duration, empty: the organization default), `reason`, `ticket` (optional ITSM ticket key, [jit.md](jit.md#request-ticket)) | `request_id`, `status`, `url` |
| `run_status` | none | Status, actions used and left, expiry and the approvals the run waits for |
| `propose_plan` | `reason`, `steps` (`resource` and one of `command`, `query` or `request`), `ttl` | `status` (`pending_approval`, `not_required`), `approval_id`, `url`, `steps` with their `decision`. Rules in [mcp-remote.md](mcp-remote.md#propose_plan) |
| `<resource>__<tool>` | The upstream tool's arguments | The upstream tool's result: the approved tools of the `mcp` resources the agent may reach (`AgentService.ListProxyTools`), [mcp-proxy.md](mcp-proxy.md#agents) |

`ssh_exec` runs one command without a terminal through the resource's gateway, with the run certificate and the gateway host key from `list_resources` (no trust on first use). A relative path starts at the login's home directory. Output is stdout and stderr together, at most 64 KiB; the rest is dropped and `truncated` is set. The gateway holds a command that needs an approval for at most 50 seconds and writes its notice `Waiting for approval …` to stderr. If the approval does not come in that time, the gateway refuses the command with `Approval required <id>: <url>; rerun after approval` (exit code 1) and the command never runs from that wait. `ssh_exec` returns that refusal as `pending_approval` with the link, but only when the approval is a pending request of the run that the gateway's notice named. Call `ssh_exec` again with the same resource and command once it is approved: the rerun reuses the approval for 10 minutes. A call that ends while the gateway still waits (a `timeout` under 50 seconds, a cancel, or no answer within 100 seconds of the notice) is `error` with `… while waiting for an approval; the command may have run, check before running it again`, and keeps the approval's `approval_id` and `approval_url` when the approval is a pending request of the run for that resource and command. A refusal whose approval is not such a request is `error` with `the approval refusal names no pending request of this run; the command may have run, check before running it again`. Give a command that may need an approval a `timeout` of more than 50 seconds. A refusal of the gateway is `denied` with its message (`Command denied: …`, `Access denied`); `Agent limit exceeded`, `Agent run is not active`, `Gateway is not ready, try again later`, `Gateway is busy, try again later`, `You have too many open sessions on this gateway, close some and try again` (the sessions of an agent count for its sponsor) and a target the gateway could not reach (`Connection to <resource> failed`, `Login to <resource> failed`, `SSH host key mismatch for <resource>`) are `error`: the command did not run. A command the gateway ends (a lock, a revoke, the idle timeout or the max duration) has no exit code and is `error` with `the session ended without an exit status`.

`db_query` runs one statement on a database resource ([databases.md](databases.md#agent-sessions)) through a warm session: the first call opens it, later calls of the run reuse it, and it closes with the run. The gateway logs in to the database with the agent credential; the agent never sees a credential. Only a database whose agent credential is verified (`ok`) is listed and reachable: any other is `resource <name> not found`. A refused query is `denied` with the gateway's message (`werbot: query denied: …`); an error of the database is a tool error and the session stays open. On PostgreSQL the gateway holds a query that needs an approval for at most 50 seconds and sends its notice `werbot: Waiting for approval …`. If the approval does not come in that time, the gateway refuses the query with `werbot: approval required <id>: <url>; rerun after approval` and drops it: the held query never runs. `db_query` returns that refusal as `pending_approval`, but only for the approval that the gateway's notice named (any other such text is `denied`). Call `db_query` again with the same resource and query once it is approved. If the gateway does not answer within 100 seconds of its notice, the call is an error that says the write may have run: check before you run it again. A MySQL, MariaDB, Redis, MongoDB or Elasticsearch gateway sends no such notice: it refuses the text at once, and `db_query` runs it again every 5 seconds for up to 50 seconds before it returns `pending_approval`. An approved write runs as one statement outside a transaction, with the resource's primary credential. For 10 minutes after the approval the same text with the same parameters in the same database runs again without a new approval. The tool is marked destructive (`destructiveHint`): its text can change data where a rule allows it.

A warm session is an open session of the run: each database the run queries and each site it sends requests to holds one `max_concurrent` slot (default 4) until the run ends, so four warm sessions leave no slot for `ssh_exec`. A warm session keeps the output filter and session gates it opened with (Enterprise PII masking, moderation), so a snapshot that changes a module's rules closes the run's warm `db_query`, `http_request` and `mcp` sessions (`access_revoked`): the run goes on, and its next call opens a new session under the new rules. A call running on such a session at that moment fails as on a broken session. An `ssh_exec` already running finishes with the rules it started with; the next one uses the new rules. Command, query and request rules need no reopen: each call is decided on the current snapshot.

### `http_request`

`http_request` sends one HTTP request to a `site` resource ([apps.md](apps.md)) through its gateway, which decides each request by its class and adds the credential of the resource. By default an agent sends `read` requests only. An application with JWT or header sign-in sees the agent as its sponsor, with the sponsor's role ([apps-presets.md](apps-presets.md#agents)). Secrets in the answers are masked, within [these limits](apps-presets.md#what-agents-do-not-see).

- **Input.** `path` starts with `/` and may hold a query; `query` is added to it. The limits are 8 KiB for `path`, 64 keys and 8 KiB for `query`, 32 `headers` (names up to 64 bytes, values up to 4 KiB) and 1 MiB for `body`, which is JSON or text. Path, query and headers together stay within 64 KiB. Connection headers, `Host`, `Content-Length`, `Werbot-Token` and `X-Werbot-*` are refused, and so is `role` on a `site`. Refused input is a tool error and sends nothing.
- **Answer.** `status` `ok` means that the application or the gateway answered: read `http_status`. Of the headers the agent gets `Content-Type`, `Content-Length`, `Location`, `Retry-After` and `ETag`. The body is cut at 64 KiB (`truncated`); one that is not UTF-8 text comes in `body_base64`. A header value over 8 KiB is left out: `truncated` is set and `message` names it. Redirects are not followed: call again with the path of `Location`. Protocol upgrades are an `error`.
- **Refusals.** The gateway marks the answers it writes itself. Of the answers with an `http_status`, only those set `denied`, `pending_approval` or the gateway's text in `message`. An application that answers with the same status and text is `ok` with its own `http_status`. `denied` has the gateway's text in `message` and the classes in `body`. Any other answer of the gateway stays `ok` with its text in `message`, cut at 1 KiB: a used-up request budget is `http_status` 429 with the seconds to wait. An answer to `HEAD` has no text: `message` then has only the status. A session that the gateway does not open has no `http_status`: `Access denied` is `denied`; over stdio `Agent limit exceeded` or `Gateway is not ready, try again later` is `error`, over `/mcp` a tool error. A request that the gateway's HTTP server refuses before the policy sees it (an unknown `Expect` value is 417, for example) carries no mark: it is `ok` with its `http_status` and no `message`.
- **Approvals.** `pending_approval` comes at once with `approval_id` and `approval_url`. Call again with the same resource, method, path, query and body once it is approved; for 10 minutes after the approval that request goes out any number of times. This holds for `HEAD` too, whose answer names the approval in a header. A refusal that names no pending or approved request of the run is `denied`.
- **Time.** A call ends after 60 seconds. When no answer came, the error says if the request may have reached the application: check before you send it again. The gateway's 502 says the same, also when it only could not mask the answer. `http_request` never repeats such a request by itself.
- **Transcript.** The tool call keeps `body_sha256` and `body_bytes` instead of the body, and of the header values only `Content-Type` and `Accept`. Values of secret-named query keys are masked. When the arguments are too long to record, `query`, `path` and `headers` are kept as hash and size.

The calls of a run to one resource share a warm session, which the first call opens. It is one action of `max_actions`, whatever the number of requests, and holds a `max_concurrent` slot. It closes with the run or after 5 minutes without a call. Two calls at once open two sessions, and one stays. A session that ended while no call used it is opened again on the next call. So it is after an answer over 64 KiB, an answer that closes the connection, a protocol upgrade, a refusal sent before the body was read, a timeout or a canceled call.

`werbot mcp` keeps one SSH connection per resource for `ssh_exec`, so a run of many commands opens the relay once. The connection closes after 1 minute without a call and at the end of the run, and it is replaced when the certificate, the address or the gateway changes. A gateway that drains takes no new calls on it. Switching the relay of a pool off reaches a running agent within 60 s. Every `db_query` session and every `mcp` stream has its own connection. A command that has ended still counts toward `max_concurrent` until the gateway reports its end, so on a gateway of 1.3 or newer a session over the limit waits up to 2 seconds for a free slot before it is refused with `Agent limit exceeded`; the command did not run. A gateway of 1.1 or 1.2 refuses at once, and so does the server when 64 other starts already wait on its replica.

## `werbot agent run`

`werbot agent run -- <cmd> [args]` runs any program as an agent run, for tools that call `ssh` themselves:

```sh
werbot agent run --agent ops --reason "nightly check" -- ./check.sh
```

- The run directory `<WERBOT_HOME>/runs/<run id>` (`0700`, files `0600`) holds the run key and certificate, `known_hosts`, an `ssh_config` with one `Host <resource>` block per ssh resource and `bin/ssh`, a wrapper that runs the system `ssh` with that config. The directory is removed when the program exits, also after a failed start.
- For a pool with the [relay](gateway.md#relay), `werbot agent run` listens on `127.0.0.1` at a random port per pool and forwards each connection to the gateway: the SSH address, the WebSocket URL, then the relay. The block of that `ssh_config` points `ssh` at the port, so the token stays in `werbot` and never reaches the program. A pool with no relay keeps its address, or `werbot proxy <ws_url>` for a WebSocket pool.
  - At most 64 connections are open over all ports of a run. The next one is closed without a dial, and `ssh` prints `kex_exchange_identification: read: Connection reset by peer`.
  - Every local user of the machine can connect to the port and reach the gateway's SSH login. That gives them a path they would not have without a token, but not a login: that needs the run key, a `0600` file in a `0700` directory. They can use up the 64 places and the 120 opens a minute that your account has at this address ([gateway.md](gateway.md#relay)).
  - When the server refuses the run (ended, paused, frozen, locked) or its token, `werbot` prints the reason, for example `cannot sign in again: the server refused the agent run: it has ended or is paused (403)`, and each connection ends; the local ports of `tcp` and `udp` resources close for good.
  - The ports live while `werbot` lives. An interrupt reaches the program first and the forwarder stays until the program has left. A `kill -9` of `werbot` ends the program's open `ssh` sessions. Local ports of `tcp` and `udp` resources close at the interrupt, while the program may still run for up to 2 s.
  - A connection that opened no session when the run ended stays until the idle limit of the gateway (`WERBOT_GATEWAY_IDLE_TIMEOUT`, `5m`).
- A resource whose name does not match `^[a-z0-9-]{1,63}$` is left out of the `ssh_config` with a line on stderr; the server never makes such a name.
- The program runs with `bin` first on `PATH`, an empty `SSH_AUTH_SOCK` (your SSH agent stays hidden) and without `WERBOT_HOME` and `WERBOT_SERVER`. `ssh <resource> <command>` inside it is the agent. The `ssh_config` offers only the run key (`IdentitiesOnly yes`, `IdentityAgent none`), never the keys of an SSH agent.
- On Windows the wrapper is `bin\ssh.cmd`. The program itself is found in `bin` first, and so is `ssh` for a child that looks programs up through `PATHEXT` (`cmd`, PowerShell, Go). A child that starts `ssh` without that lookup (for example Python `subprocess` or Node `child_process` without a shell) runs the system `ssh.exe` with your own configuration instead. The Windows OpenSSH agent listens on a fixed named pipe, so an empty `SSH_AUTH_SOCK` does not hide it from such a child. Use an [agent profile](#isolated-an-agent-profile) under another Windows user to keep your keys out of the agent's reach.
- The certificate is renewed while the program runs. The exit code of the program is the exit code of `werbot`; Ctrl-C reaches the program; a program that has not left 2 seconds later is killed.
- `--resource` limits the setup to the named resources. A `tcp` or `udp` resource named there gets a local port as in [`werbot connect`](connect.md). The baseline gives agents no ports: allow them with a custom Cedar policy, for example

```cedar
permit (principal is Werbot::Agent, action == Werbot::Action::"tcp.connect", resource == Werbot::Resource::"<resource id>")
when { principal.sponsor == Werbot::User::"<sponsor user id>" };
```

The banner on stderr prints the run id, the wrapper and the MCP config for the same agent.

## Profile modes

The CLI that runs the agent needs a credential. There are two modes.

### Shared: the sponsor's profile

`werbot mcp` and `werbot agent run` use your own profile in `~/.werbot` and print one warning on stderr:

```text
warning: the agent runs as your OS user and can read your werbot profile in /home/alice/.werbot; isolate it with "werbot agents profile create"
```

This is a documented limit. The agent process runs as your OS user, so it can read your refresh token and key and act as you, past its baseline. A different `HOME` or `WERBOT_HOME` under the same OS user does not change that. Use the shared mode only with an agent you would trust with your own login.

### Isolated: an agent profile

An agent profile can only start runs of one agent. Create it for another OS user or a container:

```sh
werbot agents profile create claude --dir /srv/agent-claude/.werbot --label build-box
sudo chown -R agent /srv/agent-claude/.werbot
sudo -u agent env WERBOT_HOME=/srv/agent-claude/.werbot werbot mcp
```

In an MCP config set `"env": {"WERBOT_HOME": "/srv/agent-claude/.werbot"}` next to `command` and `args`. The directory must be missing or empty; it gets the server, the agent and a refresh token of the profile, never your tokens, key or certificate.

- The profile's access token is good for one thing: the token exchange for a run of its agent. Every API call with it is `Unauthenticated`, an exchange for another agent `invalid_scope`.
- Lifetime: `--ttl` from `1h` to `90d`, at most the organization's `cli_session_max` (default and maximum). An idle profile expires after `cli_session_ttl`.
- At most 5 live profiles per agent.
- A profile is revoked by `werbot agents profile revoke <id>`, on **AI agents**, **Profiles**, by freezing or deleting the agent, when the sponsor leaves the organization and when the sponsor's password changes. A revoked profile starts no run, and the live run tokens and certificates of its runs stop at the next request or connection.
- `werbot status` and `werbot logout` work with an agent profile; other commands refuse it.

`werbot mcp` and the remote endpoint ([mcp-remote.md](mcp-remote.md)) serve the same tools through one implementation. Each tool call is recorded with a `source`: `client` for calls over stdio and `agent run`, `server` for calls over `/mcp`.

## What an agent may do

Agents cannot use Kubernetes clusters ([kubernetes.md](kubernetes.md#tokens-sessions-and-access)).

### Baseline

Every agent gets built-in policies (`agent:baseline:<name>` in the decision reasons). They come on top of the sponsor's bindings, grants, rules and locks:

| Baseline | Effect |
| --- | --- |
| `connect` | An agent opens exec sessions only (`<type>.connect` with kind `exec`); databases follow `db_connect`, web applications `l3_connect`. |
| `read` | A command whose classes are exactly `read` runs. |
| `dangerous` | `destructive`, `secrets` and `egress` are denied, even under an `allow` rule. |
| `terminal` | No shell, no PTY and no command console. |
| `sftp` | No file transfer: `ssh.sftp` is denied, even under a custom `permit` ([sftp.md](sftp.md#agents)). |
| `remote_forward` | No remote port forwarding (`ssh -R`), even under a custom `permit`. |
| `db_connect` | An agent opens a database only when its [agent credential](databases.md#agent-credential) is verified. |
| `db_read` | A query whose classes are exactly `read` runs. |
| `db_readonly` | Without a verified agent credential the database is denied, even under a custom `permit`. |
| `mcp_connect` | An agent opens `mcp` sessions ([mcp-proxy.md](mcp-proxy.md#agents)). |
| `mcp_read` | A tool call whose classes are exactly `read` runs. |
| `l3_connect` | An agent opens web applications (`site`), with a token or `http_request`. |
| `l3_read` | A request of a web application whose class is exactly `read` goes out ([apps-presets.md](apps-presets.md#agents)). |
| `frozen` | A frozen agent is denied everything. |
| `blocked_runs` | A paused or locked run is denied everything. |

So by default an agent runs `read` commands (`ls`, `cat`, `grep`, `uname`, …) and sends `read` requests to web applications where its sponsor may, and nothing else. `read` still reads any file the login can read; limit it with a folder rule (below). Ports (`tcp`, `udp`) need a custom `permit`.

### Command rules for agents

[Command rules](policies.md#command-rules) take agents as subjects: `all_agents`, or users and teams, which mean the agents those users (or team members) sponsor. `all_users` covers people only.

- `allow` lets an agent run a command whose classes are all among the rule's classes (`write`, `opaque`, `privilege`; list `read` too for commands that also read, such as `cat a > b`). It never lifts the `dangerous` baseline.
- `approval` asks a person before an agent runs such a command; the same "all among the rule's classes" applies.
- `deny` refuses them, as for people.

A command of an agent runs only when the sponsor's pass and the agent's pass both allow it. An approval is asked only when every refusing pass asks for one.

### Folder rules for agents

[Folder rules](policies.md#folders) take the same subjects. An exec of an agent starts in `~`, so write home folders with `~`. A tight setup lets an agent read only its project and logs:

```text
name: agents-read-scope   subjects: all_agents   access: read   effect: only   paths: ~/app/**, /var/log/**
```

An `approval` folder rule for an agent lifts the path refusal once approved; it does not widen the classes.

### Command approvals

When a command, query or HTTP request of an agent needs an approval, the approvers of the policies with `all_agents` among the requesters decide; without such a policy the owners and admins do ([jit.md](jit.md#approval-policies)). A sponsor who is one of them decides for their own agent only while nobody else can, and never under `four_eyes` or a module rule ([jit.md](jit.md#sponsors-of-agents)). An approval belongs to the run: the same command on the same resource in the same run reuses it while it is pending and, any number of times, for 10 minutes after it was approved. An approved plan covers its steps longer, until its `ttl` ([jit.md](jit.md#plan-approvals)).

### Access requests

`request_access` needs an approval policy with `all_agents` among its requesters. The grant goes to the sponsor, so it opens the resource to the sponsor's own sessions too ([jit.md](jit.md#access-requests)).

## Limits

Each agent has limits; a run takes them when it starts, so a change applies to new runs only.

| Limit | Default | Range |
| --- | --- | --- |
| `max_actions` | 100 | 1 to 10000 sessions per run |
| `max_duration` | 1h | 1m to 1h |
| `max_concurrent` | 4 | 1 to 32 open sessions per run |
| `max_rows` | 1000 | 1 to 100000 rows per query result |
| `max_result_bytes` | 1 MiB | 1 KiB to 64 MiB of row data per query result |
| `statement_timeout` | 30s | 1s to 10m, whole seconds, per statement |
| `max_queries` | 1000 | 1 to 100000 queries per database session, or requests per `site` session, those that got a 429 of the request budget included (past it the warm session refuses every request until the run makes no `db_query`, `http_request` or proxy tool call for 5 minutes); on MySQL, MariaDB, Redis, MongoDB or Elasticsearch each rerun of a pending `db_query` (every 5 seconds) counts as a query |

The four database limits apply to every database session of the agent ([databases.md](databases.md#agent-sessions)); set them on **AI agents**, **Limits**. Of the four, a web application has `max_queries` and `max_result_bytes`, the size of an answer the gateway masks. An action is a session the gateway opens. Past a limit the command is refused with `Agent limit exceeded` before it connects to the resource; that refusal is not a denial. `max_concurrent` waits up to 2 seconds for a free slot first (gateway 1.3 or newer, and fewer than 64 other starts waiting on the replica; otherwise it refuses at once), `max_actions` refuses at once. The sessions on a gateway [without a link](failure-modes.md#a-gateway-without-a-link-to-the-server) take no slot of `max_concurrent`; once the gateway is back they do, and the run starts none until one is free. A run also records at most 1000 tool calls, each with arguments up to 16 KiB.

- A run past its `max_duration` refuses new actions at once, but its open sessions end when the expiry job ends the run, which runs every minute: up to about one minute later.
- If the server fails to sign the run token after it started the run, the client gets no token and the run stays `running` without one until it expires.
- The gateway decides an agent missing from its policy snapshot as active for 30 seconds after the agent's SSH login. A session of a deleted agent opened in that window ends at the next re-evaluation, up to about 90 seconds after the login.

### Pause after denials

Five policy denials in a row pause the run. The count belongs to the run and starts again only after an allowed SSH command, after a person resumes the run, or when the last counted denial is more than 10 minutes old. A new shell, SFTP, database, site or MCP session does not reset it. A denied query or request on a warm session counts, and an allowed one does not reset the count, so five denials pause the run even with allowed calls between them. On a warm session only a refusal of the policy that no approval can lift counts: a pending or refused approval, a used-up query limit and a request budget do not. A paused run refuses every tool call, `run_status` included, with `agent run is not active`. A person resumes it on the run page (**Resume**, `ResumeRun`). Right after a resume the gateway may refuse the run for about a second more, until its next policy snapshot. Refusals by the run's own state (a paused or ended run, a frozen, locked or deleted agent) are audited as denials but never count toward the pause.

A denial of a `secrets` or `egress` command emails `agent_alert` to the sponsor and to every owner and admin.

## Kill switch

Owners and admins stop agents with a [lock](jit.md#locks):

| Target | Stops |
| --- | --- |
| `agent_run` | One run. |
| `agent` | Every run of one agent. |
| `agents_of_user` | Every agent of one sponsor. |
| `all_agents` | Every agent of the organization. |

A lock ends the open sessions of the matched runs, usually within about 2 seconds (`access_revoked`; a command cut short this way has no exit status), and refuses their next tool call (`agent is locked`); a locked agent gets no new run. Only a lock is the owner and admin kill switch: the sponsor cannot remove it.

**Freeze** on **AI agents** (`UpdateAgent` with status `frozen`) stops one agent in the same way and also revokes its profiles, but the sponsor can unfreeze their own agent. Right after an unfreeze, as after a resume, the gateway may refuse the agent for about a second more, until its next policy snapshot. **Delete agent** removes the agent with its runs and tool calls and ends its open sessions; the sessions and approvals stay in the history.

In the shared profile mode without `--agent`, the agent name is the name the MCP client reports. A client that reports another name runs as another agent, which a lock on the first agent does not stop. To stop every agent of a sponsor, lock `agents_of_user` (or `all_agents`).

## Run timeline

The run page shows what the run did, newest first:

- **Tool calls**, reported by the client (`werbot mcp`): the tool, its arguments masked by key, the traceparent and the status.
- **Sessions**, **approvals** and **denials**, recorded by the gateway and the server: the command, its classes, the exit code and the recording.

An exec session of an agent stores its tool call, its exit code and `output_sha256`, the SHA-256 of the output as recorded. A warm session (`db_query`, `http_request`, a proxied tool) serves many calls and names none: match its query log to the tool calls by run and time, and for `http_request` by method and path. A line of an approved request names no approval; look for the approval of the run with the same method, path and query. The output of agents is masked by default (`mask_output = agents`, [policies.md](policies.md#output-masking)); the hash is of the recorded, unmasked output and matches the replay.

## Custom Cedar for agents

Agents are `Werbot::Agent` entities with `sponsor` (a `Werbot::User`) and `status`. The context adds `kind` (`exec`, `terminal`, `stream`, `datagram`, `http`) and `run_id` (empty for people). A `permit` written as `permit (principal, …)` matches agents too; write `principal is Werbot::User` to limit it to people ([policies.md](policies.md#custom-cedar)). A custom policy cannot lift a baseline `forbid`.

## MySQL and MariaDB databases

Agents reach a `mysql` resource ([databases.md](databases.md#mysql-and-mariadb)) with the second credential (slot `agent_readonly`) for the account `agent_username`, up to 80 bytes. Grant that account reads only:

```sql
CREATE USER 'werbot_agent'@'%' IDENTIFIED BY '…';
GRANT SELECT, SHOW VIEW ON app.* TO 'werbot_agent'@'%';
```

A gateway of the pool checks the credential when it is set and every 10 minutes, with the statuses of [databases.md](databases.md#agent-credential). It logs in as `agent_username` and reads `SHOW GRANTS` and the server's `mandatory_roles`. Only `SELECT`, `SHOW VIEW` and `USAGE` pass (a column list is ignored). Any other privilege (`INSERT ON app.*`), `GRANT OPTION`, a role grant, a non-empty `mandatory_roles`, a line it does not recognise and a login failure are findings; the status is `has_write` with the first five, or `error`. Roles are not accepted: `SHOW GRANTS` names a role and not what it holds, so the check cannot see what the role allows.

The check does not look at views and routines that run with their definer's rights (`SQL SECURITY DEFINER`). The agent session's `READ ONLY` mode bounds them, not the account.

- The agent session logs in as `agent_username` with `SET SESSION TRANSACTION READ ONLY` and the agent's statement timeout: `max_execution_time` on MySQL or `max_statement_time` on MariaDB. The connection of an approved write gets the same timeout, but MySQL applies `max_execution_time` to `SELECT` only, so there an approved write has no time bound; on MariaDB `max_statement_time` bounds it. The agent baseline allows `read`; `write`, `privilege` and `opaque` (also a text with a versioned comment, as `mysqldump` writes) are denied unless a command rule allows them or asks for an approval. `COM_RESET_CONNECTION` is refused.
- The limits of [Limits](#limits) are counted per reply: each `COM_STMT_FETCH` of a cursor gets the full `max_rows` and `max_result_bytes`, so an agent can page past `max_rows`; `max_queries` (`query limit <n> reached`) and the statement timeout still bound it. A reply past a limit ends after the rows within it with ERR 1317 (`70100`) `werbot: result truncated at <n> rows` (or `bytes`), and the gateway sends `KILL QUERY` on a second connection before the next command; `db_query` shows `truncated`.
- An approved `write` runs as one text statement (`COM_QUERY`) outside a transaction, on a connection of its own as `username` with the primary credential: a prepared statement, `COM_INIT_DB` and a statement inside a transaction are refused before an approval is asked (`approved writes require a text query`, `approved writes run outside a transaction`).

## Redis, MongoDB and Elasticsearch databases

Agents reach a `redis` ([redis.md](redis.md)), `mongodb` ([mongodb.md](mongodb.md)) or `elasticsearch` ([elasticsearch.md](elasticsearch.md)) resource with the second credential (slot `agent_readonly`); the gateway checks that its rights are read only, with the statuses of [databases.md](databases.md#agent-credential). Create the account on the database:

```
# Redis: the primary user of the resource also needs +acl|getuser for the check
ACL SETUSER agent on >… ~* -@all +@read +ping

// MongoDB: the role read on a database other than $external, or readAnyDatabase in admin; any other role is a finding
db.getSiblingDB("admin").createUser({ user: "agent", pwd: "…", roles: [{ role: "read", db: "app" }] })

# Elasticsearch: a role with read, and an API key or a user with it
POST /_security/role/werbot_agent
{ "indices": [{ "names": ["*"], "privileges": ["read"] }] }
POST /_security/api_key
{ "name": "werbot-agent", "role_descriptors": { "read": { "indices": [{ "names": ["*"], "privileges": ["read"] }] } } }
```

The query of `db_query` is one request in the language of the type, and its rows are:

| Type | `query` | Rows |
| --- | --- | --- |
| `redis` | One command in `redis-cli` form, for example `GET key`. Commands that leave more than one reply (`SUBSCRIBE`, `MONITOR`, `HELLO`, `RESET`, `QUIT`, `CLIENT REPLY`, `REPLCONF`, `SYNC`, `PSYNC`, `SCRIPT DEBUG`) are refused. | Column `value`: one row per element of an array reply, else one row. |
| `mongodb` | One command as relaxed Extended JSON with a string `$db`, for example `{"find": "orders", "filter": {}, "$db": "app"}`. | Column `document`: the first batch of a cursor (an open cursor is killed and `truncated` is set), else column `result` with the reply. |
| `elasticsearch` | `METHOD /path?query`, then a space or a newline and the body. | Columns `_index`, `_id`, `_source` for the hits of a search, else column `response` with the body, kept up to 1 MiB (`truncated`). |

For these three types the gateway applies `max_queries` and `max_result_bytes`, not `max_rows` or `statement_timeout`: `db_query` keeps at most `max_rows` rows itself (1000 when unset). The limits are counted per reply: each `SCAN` or `getMore` page or scroll step gets the full `max_result_bytes`, so an agent can page past it; `max_queries` bounds the session. Past `max_result_bytes` the reply is cut (Redis: the element that crosses it becomes `ERR werbot: result exceeds <n> bytes`; MongoDB: the frame becomes `Unauthorized`; Elasticsearch: 403, or the chunked reply is cut). An approved `write` runs as one command on a connection of its own with the primary credential, outside `MULTI` and transactions.

## Honest limits

- The shared profile mode does not isolate the agent from its sponsor ([Profile modes](#profile-modes)).
- A run token sent to `/oauth/revoke` ends the CLI session it was exchanged from: in the shared mode that is the sponsor's login. An agent can only cut access this way, never gain it.
- Over stdio and `agent run` the tool call record comes from the client; over `/mcp` from the server. The sessions, approvals and denials come from the gateway.
- The outcome of a tool call is committed asynchronously: a database crash may leave the last calls `running` in the timeline.
- A run lasts at most 1 hour. MCP is served over stdio by `werbot mcp` and over HTTPS by the server ([mcp-remote.md](mcp-remote.md)).
- `db_query` speaks PostgreSQL, MySQL, MariaDB, Redis, MongoDB and Elasticsearch; the guarantee that an agent cannot write is the rights of the agent credential (and, on MySQL, the read-only session), not the query classifier.
