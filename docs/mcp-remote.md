# Remote MCP

`werbot-server server` serves an MCP endpoint over HTTPS at `<WERBOT_PUBLIC_URL>/mcp`. An MCP client (Claude Code, Cursor, Codex or any client that speaks Streamable HTTP and OAuth 2.1) connects by URL, with no `werbot` binary on the machine. The agent acts for the person who consents, its **sponsor**, exactly as with [`werbot mcp`](agents.md#werbot-mcp): same tools, same baseline, same limits and kill switch. This guide covers connecting a client, consent, the endpoint's rules and limits, `propose_plan`, and running it behind a reverse proxy.

## Connect a client

The URL is `WERBOT_PUBLIC_URL` plus `/mcp`, for example `https://werbot.example.com/mcp`. Use exactly that origin: the endpoint's resource identifier is `<WERBOT_PUBLIC_URL>/mcp`, and a client that connects through another origin (for example the web domain) fails the RFC 9728 resource check.

- Claude Code: `claude mcp add --transport http werbot https://werbot.example.com/mcp`, then `/mcp` in Claude Code to log in.
- Cursor and Codex: add a remote (HTTP) MCP server with the same URL in their MCP settings. Do not set a client ID or secret: the client identifies itself with a URL.

On the first request the client gets `401`, reads the protected resource metadata, opens the browser at the Werbot authorization page and finishes the OAuth flow. The tokens stay in the client; the server never gives the client token to a gateway or a resource.

## Consent and the agent

The authorization page shows the client name, the host it returns to and the agent it will act as. After you approve, Werbot:

- creates an agent named after the client (the same name rules as `werbot mcp`) for you, or reuses yours of that name, with the default [limits](agents.md#limits);
- opens a client session bound to that agent. It appears in your CLI sessions (Profile, CLI sessions, [cli.md](cli.md#cli-sessions)); you can revoke it there; to stop it at once, lock or freeze the agent or pause or end its run ([agents.md](agents.md#kill-switch)). A `cli_session` lock does not stop it: a gateway matches that lock against SSH certificates and app tokens of the CLI session, and the client's MCP calls use neither; it is not an [agent profile](agents.md#isolated-an-agent-profile).

If the request expires or is decided elsewhere at the same moment, consent may leave the agent created without a session. The agent is harmless and appears on **AI agents**.

The first `tools/list` or tool call of a client session starts an agent run (or finds the one it started); later calls use it. A run ends like any other run ([agents.md](agents.md#model)): at `max_duration`, by a person, by a lock, or when its client session is revoked; the next call of the same client session then starts a new run. A run paused after denials stays paused until a person resumes it ([agents.md](agents.md#pause-after-denials)).

### Allowed clients

Owners and admins set `mcp_allowed_client_domains` in **Settings, General**: a list of host names. A client is accepted when the host of its `client_id` URL is listed or is a subdomain of a listed name. An empty list accepts any client; `werbot-cli` is always accepted. Narrowing the list stops new consents only: it does not end existing MCP sessions. Revoke those in the CLI sessions list, or freeze the agent ([agents.md](agents.md#kill-switch)).

## Standards

| Standard | What Werbot does |
| --- | --- |
| RFC 9728 | `/.well-known/oauth-protected-resource/mcp` (also at the root path) names the resource `<WERBOT_PUBLIC_URL>/mcp`, the authorization server and scope `mcp`. A `401` carries `WWW-Authenticate: Bearer resource_metadata="…"`. |
| RFC 8707 | The token's audience is exactly the resource `<WERBOT_PUBLIC_URL>/mcp`. A token for the API or for another resource is refused, and an MCP token never works on the API. |
| RFC 9207 | The authorization response carries `iss`; the metadata says `authorization_response_iss_parameter_supported`. |
| PKCE | Only `S256`. |
| Client ID Metadata Document | `client_id` is the HTTPS URL of the client's metadata document. There is no dynamic client registration and no `registration_endpoint`. |

A URL client is a public client: it gets an authorization code and a refresh token only. Access tokens last 10 minutes. A refresh token is single-use, and a reused one revokes the client session, so a client that lost the answer to a refresh may have to log in again ([security.md](security.md#cli-sessions-and-user-certificates)). While the server cannot reach its database, a refresh answers 503 `temporarily_unavailable` with `Retry-After`, and the refresh token stays valid. A client session ends after `cli_session_ttl` without a refresh (default 7 days) or at `cli_session_max` (default 30 days), both set in Settings, General; the client then logs in again.

### Client metadata fetch

Werbot fetches the document on `/oauth/authorize` (and, on a cache miss, when the consent page loads):

- The URL must be `https`, with a path, and without user info, query, fragment or dot segments.
- The request goes straight from the server to the internet (it never uses `HTTP_PROXY`), takes at most 5 seconds, follows no redirects, accepts `200` only and reads at most 16 KiB. Private, loopback and link-local addresses are refused on the address actually dialed.
- A document with a client secret, with no `redirect_uris` (1 to 10) or with a `token_endpoint_auth_method` other than `none` is refused, and so is a `redirect_uri` the document does not list. A valid document is cached for 5 minutes to 24 hours; errors are never cached.
- One client IP triggers at most 30 fetches a minute.

The server therefore needs direct outbound HTTPS access. A server that can reach the internet only through an HTTP proxy cannot fetch client documents, and URL clients fail on the authorization page with `400 invalid client_id or redirect_uri`.

## Tools

The endpoint serves the tools of `werbot mcp`: `list_resources`, `ssh_exec`, `db_query`, `http_request`, `request_access`, `run_status` and `propose_plan` ([agents.md](agents.md#tools); `propose_plan` is also served over stdio, rules [below](#propose_plan)). Differences from stdio:

- `ssh_exec`, `db_query` and `http_request` go through the gateway like any other session, over the server's internal entry. The gateway decides every command, query and request; a resource is never reached by the server itself.
- Tool calls are recorded with `source` `server` (stdio and `agent run` report `client`). Arguments are masked by key as before, and the body and headers of an `http_request` as in [agents.md](agents.md#http_request).
- A call ends when the HTTP request ends: a client that disconnects cancels its running tool.
- A warm session of `db_query` or `http_request` holds one gateway session of the run until the run ends or the session is idle for 5 minutes. It counts toward the run's `max_concurrent` (default 4) and takes a relay stream slot (1000 per server).

## `propose_plan`

An agent that knows its steps asks once for the whole set, instead of waiting at every `approval` step.

| Input | Meaning |
| --- | --- |
| `reason` | Why the plan is needed, shown to approvers. |
| `steps` | 1 to 50 steps in order. Each has `resource` and exactly one of `command` (an `ssh_exec` step), `query` (a `db_query` step) or `request` (an `http_request` step). |
| `ttl` | How long the approved plan lasts, `1m` to `1h`; default `1h`. It never outlasts the run. |

The server evaluates every step as the gateway would and returns each step's `decision`: `allow`, `approval` or `deny`. One case differs: a custom policy that reads the HTTP request (`context.path`, for example) sees empty values here, so the gateway may decide such a step otherwise ([apps-presets.md](apps-presets.md#custom-cedar)). All steps are decided on the policy as it was when the plan was proposed; the gateway decides each step again when it runs. With no `approval` step the result is `not_required` and nothing is stored. Otherwise it is `pending_approval` with an `approval_id` and a `url`; the agent polls `run_status` until the plan is no longer pending. Right after a server start the server's query classifier may still be warming up (or be busy); a plan with a `query` step then fails with the retryable tool error `unavailable: query classifier is warming up or busy, try again later: unavailable` instead of a decision: propose it again. The same goes for `busy, try again later`, when the server has too many checks of [custom policies](policies.md#custom-cedar) to do. Approvers decide on **Requests** like any other approval. A plan covers only its `approval` steps, as written, and the run may repeat each of them without a new approval until the plan ends; `allow` steps need nothing and `deny` steps stay denied. Rules for approvers and matching: [jit.md](jit.md#plan-approvals).

A `request` step has `method`, `path` and, for a request with a body, `body_sha256`: the SHA-256 of the exact body bytes, 64 lower-case hex digits. Only `site` resources take it. `path` holds the whole query, including what the call will pass in `query`, and is at most 8 KiB long; a longer request cannot be planned. The approved step covers the same method, path, query and body on that resource, as often as the run sends them until the plan ends. Where the preset of the site reads a body field to classify the path, the step is `deny`, because the plan has only the hash of the body; send the request itself and it asks for its own approval. A step whose text contains a value of the resource's credential never matches either: the approval keeps that value masked, so the request asks again.

The transcript keeps the values of secret-named query keys in `path` masked; approvers see the whole step. When the arguments are too long to record, it keeps the hash and size of long texts, or of the whole list of steps with their number; the hashes are of the masked text.

## Limits and responses

| Case | Response |
| --- | --- |
| `GET`, `DELETE` or any method but `POST` | `405` with `Allow: POST` |
| `Origin` present and not the web or server origin | `403` |
| No Bearer token, or an invalid, expired or wrong-audience token | `401` with `WWW-Authenticate` including `resource_metadata` |
| Token without scope `mcp` | `403` `insufficient_scope` |
| More than 600 requests a minute per client session | `429` with `Retry-After: 60` |
| Rate counter unavailable | `503` |
| Body over 2 MiB | `413` |
| No byte of the body for 30 seconds | `408` |
| Not a single JSON-RPC object (batch, duplicate key, parse error), or `Mcp-Method` / `Mcp-Name` headers that differ from the body | `400` with a JSON-RPC error; header mismatch is code `-32020` |

The rate counter and the outcome of a tool call are written asynchronously. If PostgreSQL crashes, the last 600 ms or so of `/mcp` rate counts and call outcomes may be lost (a call then stays `running` in the timeline). Authorization never depends on them. Login, MFA and OAuth limits are counted synchronously.

Metric: `werbot_mcp_tool_overhead_seconds` (time of a tool call outside the tool itself).

## Behind a reverse proxy

`ssh_exec` may run up to 600 seconds, so give `/mcp` long timeouts and no response buffering. nginx in front of the server replicas:

```nginx
upstream werbot_servers {
    hash $http_authorization consistent;
    server server1:8080;
    server server2:8080;
}

location = /mcp {
    proxy_pass http://werbot_servers;
    proxy_http_version 1.1;
    proxy_read_timeout 620s;
    proxy_buffering off;
}
```

Any replica can serve any request. The hash on the `Authorization` header sends one client to one replica, so its warm sessions are reused. The access token changes every 10 minutes, so the client may move to another replica then; its warm sessions on the old one idle out after 5 minutes. Without the hash the endpoint still works, with a cold session more often.

Set the same `WERBOT_PUBLIC_URL` on every replica. The tools recognise an approval by its link: on a replica with another URL `http_request` returns `denied` and `ssh_exec` returns `error` for an operation that waits for an approval, although the approval exists.

`werbot-server web` proxies exactly `/mcp` to the server ([web.md](web.md)). That proxy waits 30 seconds for response headers, so a tool call that sends no early headers fails through it with `503`. For long calls, point the client at the server URL (`WERBOT_PUBLIC_URL`) directly. Clients must use `WERBOT_PUBLIC_URL/mcp` in either case.

## Diagnostics

- `401` after login: the token audience is not `<WERBOT_PUBLIC_URL>/mcp`. Check that the URL in the client equals `WERBOT_PUBLIC_URL` plus `/mcp`.
- `400 invalid client_id or redirect_uri` on the authorization page: the server cannot fetch the client's document (no direct outbound HTTPS, or the host is private) or the document is invalid.
- The consent page says the organization does not allow the client: the client's domain is not in `mcp_allowed_client_domains`.
- `agent run is paused` or `agent run is not active`: the run is paused or ended. See the run timeline on **AI agents**. A locked agent answers `agent is locked`.
- `429`: the client session sent more than 600 requests in a minute. Wait for `Retry-After`.
- Long calls end early or arrive late: the proxy's read timeout is too short or buffering is on.
- Stdio instead of remote: [`werbot mcp`](agents.md#werbot-mcp) needs no public URL and works without an OAuth client.
