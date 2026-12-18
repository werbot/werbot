# Web applications

A `site` resource puts a web application (Grafana, an admin panel, an internal API) behind Werbot. People open it in the browser at `https://<slug>.<apps domain>` after they sign in to Werbot; the gateway checks access, adds the identity or the credential the application needs and writes every request to the [query log](#query-log). Scripts and CI reach the same application through [`werbot connect`](connect.md#sites) or with a [token](#ci-and-agents).

Each application is a resource: bindings, grants (an approved access request ends in one), locks, network, country and schedule rules apply as for any other resource ([policies.md](policies.md)). No request of an application waits for an approval. The gateway of the pool reaches the application; the browser reaches only the gateway.

## Add an application

Create a resource of type `site` in a pool that has an [apps domain](#apps-domain). The configuration:

| Field | Meaning |
| --- | --- |
| `upstream` | Required. `https://host[:port][/path]`, `http://…` or `h2c://…` (HTTP/2 without TLS, for gRPC and HTTP/2-only servers). A host is required; userinfo, a query and a fragment are refused; at most 2048 bytes. |
| `ca_pem` | PEM CA certificates that verify an `https` upstream (at most 16 384 bytes). Empty: the system roots. |
| `tls_skip_verify` | Do not verify the upstream certificate. `https` only; not together with `ca_pem`. |
| `slug` | The subdomain under the apps domain: one DNS label, unique in the pool. Empty: the resource name, which must then be a valid label. |
| `jwt`, `jwt_claims` | Send the user's [identity token](#identity-for-the-application). `jwt_claims` is a subset of `email`, `groups` and needs `jwt`. |
| `pass_authorization` | Pass the client's `Authorization` header to the application. Off by default: the header is removed. |
| `log_bodies` | Put the request body in the [query log](#query-log). |
| `allow_websocket` | Allow WebSocket upgrades ([WebSocket and HTTP/2](#websocket-and-http2)). |

A path in `upstream` is a root: every request goes below it and a path that climbs above it is refused with `400`. It is not a policy boundary: access to a part of the application is a path rule (a later release); today a binding opens the whole application. A request path with an encoded separator (`%2F`, `%23`) is refused with `400 werbot: ambiguous path` when the upstream path is not `/`; with `/` the path goes as sent.

The credential of the resource (kind `basic`, `api_key`, `headers`, `cookie` or `client_cert`, see [connectors.md](connectors.md)) is optional: see [Credentials](#credentials).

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

A session ends after 1 hour without requests, at the maximum duration of the resource, on `/.werbot/logout` (also from the application: any link to it; the logout always revokes the app session on the server, and when the server is unreachable it answers `503` and keeps the cookie, so the user can try again), when an owner or admin terminates it ([web-terminal.md](web-terminal.md#terminate)), or when the user is disabled or leaves the organization, or the CLI session of a token ends. This reaches every gateway instance within 30 seconds: a running session is checked on the server at most every 30 seconds, so it can outlive its `expires_at` or its end by up to that long. After that the next request of the browser goes to the login (an unknown, foreign or ended cookie too, which the gateway deletes); another client gets `401`. A removed binding or a changed policy does not end the session: from the next policy snapshot the request is a policy denial and answers `403`.

An application belongs to one organization: a code, session or token of another organization never opens it.

## Identity for the application

With `jwt` on, the gateway sends the header `X-Werbot-Jwt-Assertion`: an ES256 JWT of the user, signed by the server key, valid 5 minutes and fetched again before it ends. Claims:

| Claim | Value |
| --- | --- |
| `iss` | `WERBOT_PUBLIC_URL` |
| `sub` | The user id (an agent's sponsor, for an agent run). |
| `aud` | `urn:werbot:resource:<resource id>`: a token for one application is useless at another. |
| `sid`, `jti`, `iat`, `exp` | App session id, a unique id, issue and expiry times. |
| `email`, `groups` | Only the ones named in `jwt_claims`; `groups` are the user's team names in this organization. |
| `agent`, `run` | An agent run only. |

The application verifies the token with the keys at `<WERBOT_PUBLIC_URL>/oauth/keys` (JWKS). Grafana, for example:

```ini
[auth.jwt]
enabled = true
header_name = X-Werbot-Jwt-Assertion
jwk_set_url = https://werbot.example.com/oauth/keys
email_claim = email
username_claim = email
expect_claims = {"iss": "https://werbot.example.com", "aud": "urn:werbot:resource:<resource id>"}
auto_sign_up = true
```

Set `jwt_claims` to `["email"]` for this. The header is added after the client's copy is removed, so a client cannot send its own.

## Credentials

A credential of the resource is added to every request; the browser and the user never see it.

| Kind | Added |
| --- | --- |
| `basic` | `Authorization: Basic …` |
| `api_key` | `Authorization: Bearer <key>` |
| `headers` | The headers of the credential. |
| `cookie` | Its `name=value` pairs in the `Cookie` header (cookies of the same name from the client are dropped). |
| `client_cert` | A client certificate in the TLS handshake with an `https` upstream. |

The gateway reads the value for each session. It is never cached, logged, audited or put in the query log; it is also masked where the application echoes it into a logged URL or body.

## What the gateway changes

- It removes request headers the application could trust as set by a proxy or an identity layer: `X-Forwarded-*`, `Forwarded`, `X-Real-Ip`, `X-Webauth-*`, `Remote-User*`, `X-Remote-User*`, `X-Werbot-*`, `Werbot-Token`, `X-Pomerium-*`, `Cf-Access-*`, `X-Auth-Request-*`, `Proxy-Authorization` and a few database-UI ones. A `_` counts as `-` and case is ignored. It then sets `X-Forwarded-For` (the client address), `X-Forwarded-Host` and `X-Forwarded-Proto`.
- `Authorization` is removed unless `pass_authorization` is on. The gateway's cookies (names starting `werbot`, `__Host-werbot`, `__Secure-werbot`) never reach the application, and the application cannot set one.
- `Location` of a redirect to the upstream's own address is rewritten to the address the browser uses.
- An unsafe request (not `GET`, `HEAD` or `OPTIONS`) with an `Origin` that is not the application's own is refused with `403` and logged as a denial: another site, `null`, another port, and another application under the same apps domain. An allowed `Origin` is rewritten to the upstream's, so applications that compare it with `Host` work. A request without `Origin` (a CLI, a token) passes. A state-changing `GET` stays the application's own protection.
- The upstream is dialed only through the gateway session, with a 10 second timeout. An unreachable upstream is `502 werbot: upstream unavailable`; the cause is not shown.

## WebSocket and HTTP/2

- With `allow_websocket` an upgrade passes when its `Origin` is the application's own; without it, or with a foreign `Origin`, it is refused before the upstream is called. The frames of both directions count as activity (the session does not idle out) and are counted in the query log line (`frames_in`, `frames_out`), not in the byte counters of the session.
- The browser can use HTTP/2 or HTTP/1.1 with the front. The gateway speaks HTTP/1.1 or HTTP/2 to an `https` upstream, HTTP/1.1 to `http` and HTTP/2 without TLS to `h2c`. gRPC works through the front to an `https` or `h2c` upstream.

## Query log

A site session is recorded as a query log: one line of kind `request` for each request, in the format of [databases.md](databases.md#query-log), with these keys:

| Key | Meaning |
| --- | --- |
| `command` | The method and the path of the client's request, without the query, never with the upstream's path prefix. The path is as the client sent it, or with dot segments resolved when the upstream path is not `/`. Credential values are masked. |
| `method`, `host`, `path`, `query` | The request. The values of the query are masked. |
| `status` | The answer status. |
| `req_bytes`, `resp_bytes` | Body bytes of the request and the answer. |
| `frames_in`, `frames_out` | WebSocket frames of each direction. |
| `body` | The request body, only with `log_bodies`: at most 64 KiB, with JSON and form values of `password`, `secret`, `token` and `key` and the credential values masked. |
| `decision` | `deny` on a request the gateway refused; it never reached the upstream. |

## CI and agents

A script sends an access token of a CLI session in the header `Werbot-Token` and the gateway redeems it for an app session of its own (the header never reaches the application). The token's user must be allowed to reach the application; the session ends when the CLI session does. For a quick local use see [`werbot connect --exec`](connect.md#sites).

An agent run token works the same way for its sponsor, but needs an own `permit` for the resource in a custom policy ([agents.md](agents.md)): by default an agent reaches no application.

## Failures

| What | What the user sees |
| --- | --- |
| Repeated refused login codes or `Werbot-Token` values from one client address (cookies and logout are not counted) | `429 werbot: too many failed attempts, try again later` with `Retry-After`; the client waits. |
| The server is unreachable | A session is checked on the server every 30 seconds: it goes on for that time, then its requests get `503 werbot: gateway is not ready, try again later` until the server is back (fail-closed). A new login is refused the same way. |
| A session ends | For about 200 ms requests of that session get `503` while it drains; then the login. |
| A new application or binding | The front may refuse it for a moment (`403` or `404`) until the policy snapshot reaches the gateway; retry. |
| The certificate expired | Browsers refuse the connection: replace the certificate ([failure-modes.md](failure-modes.md#failure-matrix)). |
| The upstream drops | `502 werbot: upstream unavailable` for the request; the session goes on. |

## Not supported

- gRPC through a local `werbot connect` port: the local port takes HTTP/1.1.
- Layer 3 path rules and request filters: a later release.
- Masking of the answers (PII): a site under a PII output rule is refused (`pii_unsupported`) until it is supported.

In Cloud, applications come with the relay of a later release.
