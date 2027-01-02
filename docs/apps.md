# Web applications

A `site` resource puts a web application (Grafana, an admin panel, an internal API) behind Werbot. People open it in the browser at `https://<slug>.<apps domain>` after they sign in to Werbot; the gateway checks access, adds the identity or the credential the application needs and writes every request to the [query log](#query-log). Scripts and CI reach the same application through [`werbot connect`](connect.md#sites) or with a [token](#ci-and-agents).

Each application is a resource: bindings, grants (an approved access request ends in one), locks, network, country and schedule rules apply as for any other resource ([policies.md](policies.md)). Inside the application every request has a class, which policies can refuse or send to an approver ([Requests](#requests)). The gateway of the pool reaches the application; the browser reaches only the gateway.

## Add an application

Create a resource of type **Web application** (`site`) in a pool that has an [apps domain](#apps-domain). The configuration:

| Field | Meaning |
| --- | --- |
| `upstream` | Required. `https://host[:port][/path]`, `http://…` or `h2c://…` (HTTP/2 without TLS, for gRPC and HTTP/2-only servers). A host is required; userinfo, a query and a fragment are refused; at most 2048 bytes. |
| `ca_pem` | PEM CA certificates that verify an `https` upstream (at most 16 384 bytes). Empty: the system roots. |
| `tls_skip_verify` | Do not verify the upstream certificate. `https` only; not together with `ca_pem`. |
| `slug` | The subdomain under the apps domain: one DNS label, unique in the pool. Empty: the resource name, which must then be a valid label. |
| `jwt`, `jwt_claims` | Send the user's [identity token](#identity-for-the-application). `jwt_claims` is a subset of `email`, `groups` and needs `jwt` or a [preset with JWT sign-in](apps-presets.md#choose-a-preset). |
| `pass_authorization` | Pass the client's `Authorization` header to the application. Off by default: the header is removed. |
| `log_bodies` | Put the request body in the [query log](#query-log). |
| `allow_websocket` | Allow WebSocket upgrades ([WebSocket and HTTP/2](#websocket-and-http2)). Off in the API, on in the web form for a new site. |
| `preset` | A built-in [application preset](apps-presets.md). |
| `header_sso_ack`, `header_sso_allowlist`, `role_rules` | Settings of presets that sign users in by a header or map roles ([apps-presets.md](apps-presets.md#header-sign-in)). |

A path in `upstream` is a root: every request goes below it and a path that climbs above it is refused with `400`. A binding opens the whole application; policies restrict parts of it by class or path. A request path with an encoded separator (`%2F`, `%23`) is refused with `400 werbot: ambiguous path` when the upstream path is not `/` or when a rule can apply to the session, which is always so for agents. Only without both does the path go as sent, so the first rule on a resource can break an application that uses such paths ([Checked requests](apps-presets.md#checked-requests)).

The credential of the resource (kind `basic`, `api_key`, `headers`, `cookie` or `client_cert`, see [connectors.md](connectors.md)) is optional: see [Credentials](#credentials).

## Requests

The gateway decides every request as the action `site.query`. `GET`, `HEAD` and `OPTIONS` are `read`, other methods and WebSocket upgrades are `write`, and a request it cannot judge is `opaque`. A [preset](apps-presets.md) (21 are built in, among them Grafana, Kibana and DigitalOcean) adds classes for dangerous paths (`admin`, `secrets`, `destructive`), and for the cloud APIs approvals, masked fields and a request budget.

- People may send every request until a [command rule](policies.md#command-rules), a preset or a custom policy says otherwise. A request that needs an approval waits for the approver.
- Agents may send `read` requests only, unless a rule opens more.
- Only the opening request of a WebSocket is decided. Its messages are [neither checked nor masked](apps-presets.md#websocket-messages-are-not-checked).

Classes, approvals, limits and the context for custom Cedar: [apps-presets.md](apps-presets.md#request-classes).

## Apps domain

Applications live under one domain per pool, for example `apps.example.com`, so that a browser keeps the cookies of each application apart.

1. DNS: point `*.apps.example.com` at the gateways of the pool (the `https` front, port 443 from the outside).
2. Start the front: set `WERBOT_GATEWAY_HTTPS_ADDR` (usually `:443`, [configuration.md](configuration.md#gateway-werbot-server-gateway)).
3. Open the pool under **Gateways** and set the apps domain with a wildcard certificate chain (leaf first, PEM) and its key, or call `GatewayService.SetAppsDomain`. The server checks that the key matches, that the leaf covers `*.<domain>` and that it has not expired; the key is sealed with `WERBOT_SECRET_KEY` and never shown again. Owners and admins only, with [fresh MFA](mfa.md#fresh-mfa-for-admin-actions). `DeleteAppsCert` removes the domain and the certificate.

The front takes the client address from the TCP peer: it reads no PROXY protocol and trusts no forwarded header. Publish it on 443 directly, or behind a layer 4 pass-through that keeps the client address; behind a load balancer that terminates the connection, network and country rules and `X-Forwarded-For` see the balancer's address.

A gateway fetches the certificate from the server at start and then about once a minute, so a replaced certificate is served within a minute and no restart. When a fetch fails the gateway keeps the last certificate and logs one line for each change of state. The UI warns 30 days before the certificate expires. Certificates are not issued by Werbot: bring one from your CA (ACME or cert-manager integration is a later release).

A gateway without a certificate (the server has none for the pool, or is older than the gateway: [upgrading.md](upgrading.md#web-applications-and-local-ports)) accepts no TLS handshake on the front.

## Sign in

1. A user opens the application from Werbot (the **Applications** card of the dashboard) or goes to its address. A browser that has no session is sent to `/.werbot/login`, which sets the state cookie `__Host-werbot_state` (60 seconds) and sends the browser to Werbot.
2. Werbot checks the user and the policy for the resource and sends the browser back to `/.werbot/callback` with a one-time login code. The code lives 60 seconds, works once and only with the state cookie of the browser that started the login, for this application and this pool. Without the cookie the code is not sent and stays unspent.
3. The gateway redeems the code, sets the session cookie `__Host-werbot_app` (`Secure`, `HttpOnly`, `SameSite=Lax`) and redirects to the page the user asked for. The cookie is the gateway's own: the application never sees it.

An [MFA rule](mfa.md#mfa-rules) that covers the application applies when the user opens it, as for any resource. The front cannot ask for a factor: when the factor of the browser's Werbot session is older than the rule allows (or too weak), the request gets `403`. Step up in Werbot, then open the application again. A token (`Werbot-Token`) uses the step-up of its CLI session the same way.

A session ends after 1 hour without requests, at the maximum duration of the resource, on `/.werbot/logout` (also from the application: any link to it; the logout always revokes the app session on the server, and when the server is unreachable it answers `503` and keeps the cookie, so the user can try again), when an owner or admin terminates it ([web-terminal.md](web-terminal.md#terminate)), or when the user is disabled or leaves the organization, or the CLI session of a token ends. This reaches every gateway instance within 30 seconds. From 15 seconds after the last check on, a request starts a new check on the server in the background; no request passes on a check that is 30 seconds old. So a session can outlive its `expires_at` or its end by up to 30 seconds. After that the next request of the browser goes to the login (an unknown, foreign or ended cookie too, which the gateway deletes); another client gets `401`. A removed binding or a changed policy does not end the session: from the next policy snapshot the request is a policy denial and answers `403`.

An application belongs to one organization: a code, session or token of another organization never opens it.

## Identity for the application

With `jwt` on, or with a [preset with JWT sign-in](apps-presets.md#choose-a-preset), the gateway sends the header `X-Werbot-Jwt-Assertion` (the preset `kibana`: `Authorization: Bearer`): an ES256 JWT of the user, signed by the server key, valid 5 minutes and fetched again before it ends. Claims:

| Claim | Value |
| --- | --- |
| `iss` | `WERBOT_PUBLIC_URL` |
| `sub` | The user id (an agent's sponsor, for an agent run). |
| `aud` | `urn:werbot:resource:<resource id>`: a token for one application is useless at another. |
| `sid`, `jti`, `iat`, `exp` | App session id, a unique id, issue and expiry times. |
| `email`, `groups` | Only the ones named in `jwt_claims`; `email` is what the user wrote in their profile, not checked by Werbot; `groups` are the user's team names in this organization. |
| `agent`, `run` | An agent run only. |
| `role` | With the preset `grafana`: the role from its [role rules](apps-presets.md#roles). |

The application verifies the token with the keys at `<WERBOT_PUBLIC_URL>/oauth/keys` (JWKS). Grafana, for example:

```ini
[auth.jwt]
enabled = true
header_name = X-Werbot-Jwt-Assertion
jwk_set_url = https://werbot.example.com/oauth/keys
username_claim = sub
expect_claims = {"iss": "https://werbot.example.com", "aud": "urn:werbot:resource:<resource id>"}
auto_sign_up = true
```

Keep `sub`, the Werbot user id, as the user name: members change their email themselves and Werbot does not check a new one, so an account found by email can belong to somebody else. For the same reason the example has no `email_claim`; it needs no `jwt_claims`. That Grafana works without `email_claim` is not verified by Werbot. With the preset `grafana` the token also carries a role ([apps-presets.md](apps-presets.md#set-up-the-application)). The header is added after the client's copy is removed, so a client cannot send its own.

### Sign in with Werbot

An application that supports OpenID Connect can use Werbot as its identity provider instead: it gets a client ID and a secret, and people sign in to it with their Werbot account ([idp.md](idp.md)). The sign-in goes through the gateway like every other request, so the rules of the resource still apply. The application then keeps a session of its own, which Werbot cannot end ([idp.md](idp.md#what-a-sign-in-does-not-do)).

## Credentials

A credential of the resource is added to every request; the browser and the user never see it.

| Kind | Added |
| --- | --- |
| `basic` | `Authorization: Basic …` |
| `api_key` | `Authorization: Bearer <key>` |
| `headers` | The headers of the credential. |
| `cookie` | Its `name=value` pairs in the `Cookie` header (cookies of the same name from the client are dropped). |
| `client_cert` | A client certificate in the TLS handshake with an `https` upstream. |

An application can renew a cookie of the credential. The browser then gets `[masked]` as its value, for people and agents, and a script of the page that reads the cookie sees the same. Werbot does not keep the renewed value: the gateway goes on sending the stored one, so replace the credential when the application stops accepting it. Cookies with other names reach the browser as sent.

The gateway reads the value for each session. It is never cached, logged, audited or put in the query log; it is also masked where the application echoes it into a logged URL or body.

## What the gateway changes

- It removes request headers the application could trust as set by a proxy or an identity layer: `X-Forwarded-*`, `Forwarded`, `X-Real-Ip`, `X-Webauth-*`, `Remote-User*`, `X-Remote-User*`, `X-Werbot-*`, `Werbot-Token`, `X-Pomerium-*`, `Cf-Access-*`, `X-Auth-Request-*`, `Proxy-Authorization` and a few database-UI ones. A `_` counts as `-` and case is ignored. It then sets `X-Forwarded-For` (the client address), `X-Forwarded-Host` and `X-Forwarded-Proto`.
- On a request that is [checked](apps-presets.md#checked-requests) it also removes headers that name another method or path, such as `X-HTTP-Method-Override`.
- `Authorization` is removed unless `pass_authorization` is on. The gateway's cookies (names starting `werbot`, `__Host-werbot`, `__Secure-werbot`) never reach the application, and the application cannot set one.
- An answer that the gateway writes itself in a site session carries the header `Werbot-Answer: gateway`. One that names an approval also has its id in `Werbot-Approval`. The gateway removes both headers from every answer of the application, so a client can tell the two apart. Answers from before the session do not carry it: the login redirect and the refusals of the front (`401`, `403`, `404`, `429`, `503`), and what the gateway's HTTP server refuses before the policy sees the request (`400`, `417`, `431`).
- `Location` of a redirect to the upstream's own address is rewritten to the address the browser uses.
- An unsafe request (not `GET`, `HEAD` or `OPTIONS`) with an `Origin` that is not the application's own is refused with `403` and logged as a denial: another site, `null`, another port, and another application under the same apps domain. An allowed `Origin` is rewritten to the upstream's, so applications that compare it with `Host` work. A request without `Origin` (a CLI, a token) passes. A state-changing `GET` stays the application's own protection.
- The upstream is dialed only through the gateway session, with a 10 second timeout. An unreachable upstream is `502 werbot: upstream unavailable`; the cause is not shown.

## WebSocket and HTTP/2

- With `allow_websocket` an upgrade passes when its `Origin` is the application's own; without it, or with a foreign `Origin`, it is refused before the upstream is called. The frames of both directions count as activity (the session does not idle out) and are counted in the query log line (`frames_in`, `frames_out`), not in the byte counters of an http session.
- The browser can use HTTP/2 or HTTP/1.1 with the front. The gateway speaks HTTP/1.1 or HTTP/2 to an `https` upstream, HTTP/1.1 to `http` and HTTP/2 without TLS to `h2c`. gRPC works through the front to an `https` or `h2c` upstream.

## Query log

A site session is recorded as a query log: one line of kind `request` for each request, in the format of [databases.md](databases.md#query-log), with these keys:

| Key | Meaning |
| --- | --- |
| `command` | The method and the path of the client's request, without the query, never with the upstream's path prefix. The path is as the client sent it, or the canonical one when the upstream path is not `/` or the request was checked. Credential values are masked. |
| `method`, `host`, `path`, `query` | The request. The values of the query are masked. |
| `classes`, `policy_ids` | The class of the request and the policies that decided it. |
| `status` | The answer status. |
| `req_bytes`, `resp_bytes` | Body bytes of the request and the answer. |
| `frames_in`, `frames_out` | WebSocket frames of each direction. |
| `body` | The request body, only with `log_bodies`: at most 64 KiB, with JSON and form values of `password`, `secret`, `token` and `key`, the secret fields of the preset and the credential values masked. |
| `approval` | The id of the approval a request went out on. |
| `decision` | `deny` on a request the gateway refused; it never reached the upstream. A request past the budget is `allow` with status 429 and did not reach it either. |
| `error` | What went wrong. `truncated`: the answer of the application broke off, or the client left or the session ended before the answer came. |

A line with `error` `truncated`, or with status `502`, does not say that the application did nothing: the request may have been carried out.

## CI and agents

A script sends an access token of a CLI session in the header `Werbot-Token` and the gateway redeems it for an app session of its own (the header never reaches the application). The token's user must be allowed to reach the application; the session ends when the CLI session does. One access token opens one application: a second one refuses it with `401`, and repeated tries end in `429` ([Failures](#failures)). Use another access token there. For a quick local use see [`werbot connect --exec`](connect.md#sites).

An agent run token works the same way for the applications its sponsor reaches, for `read` requests only by default; secrets in the answers are masked ([apps-presets.md](apps-presets.md#agents)). MCP clients use the tool [`http_request`](agents.md#http_request) instead.

## Failures

| What | What the user sees |
| --- | --- |
| Repeated refused login codes or `Werbot-Token` values from one client address (cookies and logout are not counted) | `429 werbot: too many failed attempts, try again later` with `Retry-After`; the client waits. |
| The server is unreachable | A session goes on for up to 30 seconds after its last successful check on the server. Then its requests get `503 werbot: gateway is not ready, try again later` until the server is back (fail-closed). A new login is refused the same way. |
| The server fails with an internal error, for example because it has lost its database | Running sessions behave as in the row above: such an error does not end them. A new login fails. |
| A session ends | For about 200 ms requests of that session get `503` while it drains; then the login. A request that still runs when the access is taken away (revoked, terminated, the end of a support access, a lost server in strict mode) is cut and gets no more of its answer; after the idle timeout or the maximum duration it has 1 s to finish. |
| A new application or binding | The front may refuse it for a moment (`403` or `404`) until the policy snapshot reaches the gateway; retry. |
| The certificate expired | Browsers refuse the connection: replace the certificate ([failure-modes.md](failure-modes.md#failure-matrix)). |
| The upstream drops | `502 werbot: upstream unavailable` for the request, which the application may still have carried out; the session goes on. |
| The policy refuses a request | `403` with JSON: `error`, `classes` and, for a missing approval, `approval_id` and `approval_url`. |
| A request waits for an approval | The page loads until the decision, at most `command_approval_ttl`; then the answer or `403 werbot: approval denied` or `werbot: approval timed out`. A proxy in front of the gateway must not cut the wait. |
| The approval cannot be requested | Nothing was sent. The server is unreachable: `503 werbot: approval unavailable, try again later`. Nobody could approve it: `403 werbot: approval denied` at once for a person, the `503` for an agent ([Approvals](apps-presets.md#approvals)). |
| A body over 1 MiB on a request that needs an approval or a check of the body | `413 werbot: request body too large for policy check (1 MiB)`: an upload under an `approval` rule. |
| The request budget of a cloud preset is used up | `429 werbot: request budget exceeded` with `Retry-After`. |
| The preset of the resource changed, or the user's [role](apps-presets.md#roles) on a preset with header sign-in | The open sessions end; the next request opens a new one. |

## Not supported

- gRPC through a local `werbot connect` port: the local port takes HTTP/1.1.
- Moderated sessions: a site that a moderation rule covers is refused, because an application cannot wait for a moderator.
- Live views under a PII output rule: event streams, WebSocket and gRPC are refused, so parts of a web interface may not work. Text and JSON are filtered. Images and fonts pass, but the filter does not look inside them: a scan, a chart or the metadata of an image can show personal data ([gateway.md](gateway.md#output-filters)). Response headers are not filtered.

In Cloud, applications come with the relay of a later release.
