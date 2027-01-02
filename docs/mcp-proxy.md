# MCP proxy

The resource type **MCP server** (`mcp`) puts an MCP server (Jira, GitHub, an internal tool server) behind the gateway. People reach it with `werbot connect` and any MCP client; AI agents see its tools in `werbot mcp` as `<resource>__<tool>`. The gateway holds the credential, decides every tool call with the policy, pins each tool's description and schema, and writes a query log. The MCP server is called the upstream below.

## The `mcp` type

| Field | Meaning |
| --- | --- |
| `url` | The Streamable HTTP endpoint: `https` only, a host, no user info or fragment, at most 2048 bytes (`url must be an https URL`). The gateway reaches its host and port (443 when none); the health check posts `server/discover` there without a credential. |
| `auth_mode` | `none` (default), `headers`, `oauth` or `assertion` ([Credentials](#credentials)). |
| `oauth_client_id`, `oauth_scopes` | `oauth` only: a client registered at the authorization server (at most 255 bytes) and up to 32 scopes. |
| `tool_classes` | Up to 100 rules of a tool glob (`path.Match`, 1 to 128 bytes) and 1 to 7 command classes ([Classes](#classes)). |
| `trust_annotations` | A tool the upstream marks `readOnlyHint` is `read`; the annotations join the pin hash. |
| `assertion_audience` | `assertion` only: the `aud` of the assertion; empty is the current `url`. |
| `ca_pem` | PEM CA certificates that verify the upstream (at most 16384 bytes); empty: the system roots. |

The type is `L3`, kind `stream`, recorded as a query log. Its actions are `mcp.connect` (the session) and `mcp.call` (each tool call). Every gateway session has its own HTTP client to the upstream (HTTP/2 when offered) that dials only through the gateway's own dialer, so the embedded gateway refuses local addresses by default, as for any type (`WERBOT_LOCAL_POOL_ALLOW_LOOPBACK`, [configuration.md](configuration.md#embedded-gateway)). A redirect to another scheme or host is refused.

## Credentials

The client's own headers never reach the upstream. The gateway forwards only `Accept`, `Content-Type`, `MCP-Protocol-Version`, `Mcp-Session-Id`, `Mcp-Method`, `Mcp-Name`, `Mcp-Param-*` and `Last-Event-ID`, then adds the credential of the session:

| `auth_mode` | The upstream gets |
| --- | --- |
| `none` | Nothing. |
| `headers` | Each pair of the resource's `headers` credential: a JSON object of 1 to 32 strings, at most 8192 bytes. `Host`, `Content-Length`, `Content-Type`, `Transfer-Encoding`, `Connection`, `Upgrade`, `TE`, `Trailer`, `Keep-Alive`, `Proxy-*`, `Mcp-*`, `MCP-Protocol-Version` and `X-Werbot-*` are refused; a value may not hold CR, LF or NUL. |
| `oauth` | `Authorization: Bearer` with the access token of the member (an agent: its sponsor's). |
| `assertion` | `X-Werbot-Assertion`: a JWT that Werbot signs for the member. |

A `401` to a session with `oauth` or `assertion` makes the gateway ask the server for a new credential once and resend the request; a second `401` to a tool call is `werbot: upstream rejected credentials`. Before it issues a member credential, at session start and at each refresh, the server checks that the member (an agent: sponsor and agent) may still connect to the resource.

### OAuth per member

Each member connects their own account once: **Dashboard**, **MCP connections**, **Connect** (`MCPUpstreamService.Connect`). Werbot finds the authorization server and sends the browser there; the server answers at `<WERBOT_WEB_URL>/api/mcp-upstream/callback` and the browser returns to the web UI with `mcp_connected=<resource>` or `mcp_error=<code>`. **Disconnect** deletes the member's tokens.

- Discovery: the protected resource metadata at `<origin>/.well-known/oauth-protected-resource<path>`, then at the root, whose `resource` must equal `url`; the first of its `authorization_servers` (or the origin of `url`); the authorization server metadata (RFC 8414, then OpenID), whose `issuer` must match. PKCE `S256` is required. `resource` (RFC 8707) goes with the authorization, the code and every refresh.
- Client: `oauth_client_id` when set (with an `oauth_client_secret` credential for a confidential client; it never leaves the server); else the client metadata document `<WERBOT_PUBLIC_URL>/oauth/mcp-client` when the authorization server supports it and `WERBOT_PUBLIC_URL` is `https`; else dynamic registration of a public client. A registration that issues a secret is refused: set `oauth_client_id` and `oauth_client_secret`.
- The request state is sealed with the secret key and bound to the member and organization for 10 minutes; nothing is stored until the callback. A callback after the resource's `url`, `auth_mode` or `oauth_client_id` changed stores nothing and returns `mcp_error=server_error`; the check runs before discovery and the code exchange, so a change made during them is not seen: up to 2 protected resource metadata requests, 3 authorization server metadata requests and the token request, each at most 10 s (about a minute in all). The callback runs discovery again and sends the code to the `token_endpoint` of the current authorization server metadata, never to an endpoint carried in the request; when discovery fails or finds another `issuer` than at **Connect**, no code is sent and the callback returns `mcp_error=server_error`. When the key of the organization does not serve, no code is sent either: the callback returns `mcp_error=try_again` while PostgreSQL does not answer, and `mcp_error=server_error` when the key is lost or the stored client secret is damaged. The tokens are sealed in PostgreSQL, one row per member and resource.
- A token is refreshed when it expires within 1 minute, and on a `401` (unless it was refreshed in the last 30 s), only at the issuer it came from. A refused refresh (`invalid_grant`) deletes the tokens (audit `mcp_upstream.disconnect`, reason `invalid_grant`). A new `url`, `auth_mode` or `oauth_client_id` deletes every member's tokens of the resource.
- The server, not the gateway, talks to the authorization server and the upstream's metadata, through a client that never connects to a private, loopback or other special-purpose address (RFC 6890) and follows no redirect, with a 10 s timeout and bodies cut at 64 KiB. So `oauth` needs an upstream and an authorization server on public addresses that the server reaches; for an internal upstream use `assertion`.

Audit: `mcp_upstream.connect`, `mcp_upstream.disconnect`.

### Werbot assertion

For an upstream you control, `assertion` sends `X-Werbot-Assertion`: an ES256 JWT (`typ` `JWT`, `kid` of the key) signed with the server's OAuth key, valid for 15 minutes, a new one per session and per refresh. Claims: `iss` (`WERBOT_PUBLIC_URL`), `sub` (the member's id), `email`, `aud` (`assertion_audience`, else `url`), `iat`, `nbf`, `exp`, `jti` (unique); for an agent also `agent` (the agent id) and `run` (the run id). The keys are at `<WERBOT_PUBLIC_URL>/oauth/keys` (JWKS). The upstream checks the signature with the key of the `kid`, `iss`, `aud` and the time claims:

```go
set := jose.JSONWebKeySet{} // fetched from <WERBOT_PUBLIC_URL>/oauth/keys and cached
tok, err := jwt.ParseSigned(r.Header.Get("X-Werbot-Assertion"), []jose.SignatureAlgorithm{jose.ES256})
keys := set.Key(tok.Headers[0].KeyID) // one key, else refuse
var c jwt.Claims
err = tok.Claims(keys[0].Key, &c)
err = c.ValidateWithLeeway(jwt.Expected{Issuer: "https://werbot.example.com",
	AnyAudience: jwt.Audience{"https://mcp.internal.example/mcp"}, Time: time.Now()}, time.Minute)
```

## People

```sh
werbot connect jira
# jira → 127.0.0.1:10443 (tcp)
# MCP: http://127.0.0.1:10443/mcp
```

Point the MCP client at the printed URL, for example Claude Code's `.mcp.json`:

```json
{ "mcpServers": { "jira": { "type": "http", "url": "http://127.0.0.1:10443/mcp" } } }
```

Each TCP connection of the client is one gateway session ([connect.md](connect.md)). The gateway serves only `/mcp`, refuses an `Origin` other than `127.0.0.1`, `localhost` or `[::1]` (403), and passes `GET` and `DELETE` on. `tools/list` shows only the tools the person may call, at once or after an approval; `tools/call` is decided by the policy, also for a tool the list hid; `resources/*`, `prompts/*` and the other methods pass under `mcp.connect` and are logged as `request`. Answers stream to people as they come, unmasked.

## Agents

An agent of `werbot mcp` ([agents.md](agents.md)) lists the tools of every `mcp` resource it may connect to as `<resource>__<tool>` (at most 128 characters), with the pinned description and schema, from `AgentService.ListProxyTools` (run tokens only). A tool is listed when it is pinned `approved` and a call without arguments is allowed, waits for an approval, or depends on its arguments. The list is cached per run for 60 s; `tools/list` starts the run. A call opens one MCP session per run and resource through the gateway and keeps it warm for later calls (closed after 5 minutes without a call, or with the run); it is recorded as a tool call of the run. Each warm session holds one `max_concurrent` slot of the run until it idles out or the run ends, as a warm `db_query` session does ([agents.md](agents.md)): four warm `mcp` resources leave no slot for `ssh_exec` or `db_query`.

An agent's session is narrower than a person's:

- Only `initialize`, `server/discover`, `ping`, `tools/list`, `tools/call`, `notifications/initialized` and `notifications/cancelled`; any other method is `-32601` `werbot: method not allowed for agents`; `GET` is 405.
- The client capabilities `sampling`, `elicitation` and `roots` are removed; a server request to the agent is answered `-32601`; a result that asks for input is `werbot: input requests are blocked for agents`.
- A result is masked like command output (`mask_output`, [policies.md](policies.md#output-masking)) with the values of the current and the previous credential, read up to 8 MiB (`werbot: result too large`) and cut at 64 KiB (`[truncated: <n> bytes]`).

## Policies

A session is `mcp.connect` (bindings and grants cover it). Each tool call is `mcp.call` with `context.tool` (the tool name), `context.args` (its arguments) and `context.classes`. Command rules ([policies.md](policies.md#command-rules)) cover `mcp.call` like `<type>.exec`. Agents get `agent:baseline:mcp_connect` and `agent:baseline:mcp_read`: a tool of exactly the class `read` runs; anything else needs a command rule that allows agents. The baseline `dangerous` denies `destructive`, `secrets` and `egress` as for commands.

### Classes

A tool's classes come from the first `tool_classes` rule whose glob matches its name; else `read` when `trust_annotations` is on and the upstream marks it `readOnlyHint`; else `opaque`. They hold for this resource only.

### Tool rules

**Resources**, an **MCP server** (`mcp`) resource, **Tools**, **Rules** writes custom Cedar policies named `mcp-<resource>-<n>` for a tool glob: deny, require an approval, or allow agents. For example:

```cedar
forbid (principal is Werbot::User, action == Werbot::Action::"mcp.call", resource == Werbot::Resource::"<id>")
when { context.tool like "delete_*" };
```

A denied call is the tool error `werbot: tool call denied: <message>` (the upstream never sees it), audited with the tool as the command: `session.command_denied` for a person, `session.deny` for an agent.

### Arguments

`context.args` is a closed empty record in the schema, so a policy reads an argument only under `has`; one that does not is refused when it is saved:

```cedar
forbid (principal, action == Werbot::Action::"mcp.call", resource)
when { context.tool == "transfer" && context.args has amount && context.args.amount > 1000 };
```

The arguments become Cedar values: an object a record, an array a set, `true` and `false` booleans, a number that is an integer within int64 a `Long` however it is written (`1000`, `1e3`, `1000.0`), any other number and `null` strings, a string a string. Nesting deeper than 8 (`arguments are nested too deeply`), a repeated key and invalid UTF-8 are `-32602`. A policy that fails at run time (`>` on a string) denies. A policy reads the keys exactly as written: an upstream that matches keys without regard to case may read a key in another case than the one the policy checked.

### Approvals

A call under an approval rule is a tool error at once: `werbot: approval required <id>: <url>; rerun after approval`, with `_meta` `com.werbot/approval_id` and `com.werbot/approval_url`. The approver sees `<tool> <canonical JSON of the arguments>`; once approved, the same call (same tool and arguments) runs. Arguments whose text is longer than 16384 bytes cannot be approved (`query too long to approve (16384 bytes)`).

## Tool pins

The gateway hashes each tool it lists: SHA-256 of the description, the input schema in canonical form and, with `trust_annotations`, the annotations. The server keeps one pin per resource and tool:

- A new tool is pinned `approved` (trust on first use).
- A tool whose hash changes is `blocked` at once (audit `mcp.tool.changed` with both hashes): it is hidden, and a call is `werbot: tool <name> is not available` without an upstream call.
- Owners and admins see the pins on **Resources**, the resource, **Tools**, and approve the new version or block a tool (`MCPToolService.ApprovePin`, `BlockPin`, with a fresh second factor; audit `mcp.tool.approve`, `mcp.tool.block`). An approval carries the hash the admin saw: a tool that changed again meanwhile is `tool changed since it was shown`. With a [frozen plan](failure-modes.md#a-frozen-plan) only a tool that was approved before it changed can be approved; any other approval is `organization frozen`. A tool that an admin had blocked and that changed before the server had this rule counts as approved, because that change erased the decision.
- Pins reach the gateways with the policy snapshot. A tool without an approved pin is never called, also when the report to the server fails.

A session checks a call against the hash of its last `tools/list`. A tool that changes upstream without a new list (or answers on a resumed `GET` stream) is hashed again only at the session's next list.

## Protections

- Strict JSON: valid UTF-8 and JSON (else `-32700`); one object, no batch, `jsonrpc` `"2.0"` (else `-32600`); no key repeated, also in another case, at any depth, and `params` an object (else `-32602`). A body over 4 MiB is 413; a `Content-Type` other than `application/json` is 415. The gateway decides on the body it parsed and forwards those bytes.
- `Mcp-Method`, and `Mcp-Name` of a `tools/call`, must match the body; from protocol version `2026-07-28` they are required (`-32020` `header mismatch`). `Mcp-Param-*` headers are forwarded as sent: an upstream that reads a parameter from its header rather than the body could act on a value the gateway did not check; compliant upstreams compare them.
- The SSE `id:` line of an event is passed as is; it only affects stream resumption.
- An upstream that fails is `werbot: upstream unavailable: <cause>` to a tool call and 502 to other requests.

## Query log

Each session writes a query log ([databases.md](databases.md#query-log)): a `tool_call` line per call with the tool, its classes, the decision (`allow`, `approval`, `deny`), the arguments as canonical JSON (keys matching `password`, `secret`, `token` or `key` shown as `[masked]`, the credential values masked, cut at 4 KiB), the bytes of the answer, the duration and the error; a `request` line per other request with its method.

## Honest limits

- A modified gateway of the resource's pool can ask the server for the upstream credential of any member who may connect to the resource: the server checks access, but the gateway names the member. The client IP checked at session start is the one the gateway reports, and a refresh reuses it. Fresh MFA of people is enforced by the gateway.
- An agent still lists the tools of an `oauth` resource whose sponsor has not connected; a call is the tool error `mcp upstream not connected`, finished as `error` and not counted toward the run's pause. The person's own session is refused with the same text.
- An upstream that answers a lost session with a status other than 404 leaves the agent's warm session in place until it idles out; only a 404 to a request with `Mcp-Session-Id` reaches the agent's session as is, which drops it, so the next call opens a new one.
- A gateway session reads `tool_classes` and `trust_annotations` when it starts. An open person session and an agent's warm session keep the classes they started with until they reconnect or idle out, while `ListProxyTools` uses the new ones at once: a tightened class reaches open sessions only after that, as for database configs.
- Turning `trust_annotations` on or off changes the hash of every tool of the resource, so every pin of the resource becomes `blocked`, with one `mcp.tool.changed` each, until an owner or admin approves the tools again.
- Not supported: upstreams over stdio or the old HTTP+SSE transport, dynamic client registration of MCP clients at the gateway, and revoking upstream tokens at the authorization server (RFC 7009) on **Disconnect**.
