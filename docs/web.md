# Web UI

## Topologies

- **All-in-one (default).** `werbot-server server` serves the UI itself on `WERBOT_HTTP_ADDR`, next to the API.
- **Separate web.** `werbot-server web` runs on its own host and domain. It serves the UI and proxies the paths `/werbot.` (the Connect API: the core `/werbot.v1.` and the Enterprise modules' `/werbot.ee.v1.`, [enterprise.md](enterprise.md#modules)), `/api/` (recording replay and module routes under `/api/ee/`), `/oauth/` and `/.well-known/` (the CLI's OAuth authorization server), `/saml/` (the SAML addresses of [cloud consoles](idp-consoles.md)), `/v1/ssh/` (the [SSH relay](gateway.md#relay)), and exactly `/mcp` (the remote MCP endpoint, [mcp-remote.md](mcp-remote.md)) and `/install.sh` (the [gateway install script](gateway-install.md#install)) to the server, so the browser sees one origin and no CORS is needed. The server's `Set-Cookie` passes unchanged and becomes a cookie of the web domain.

`werbot-server web` keeps no state, never connects to PostgreSQL and does not get `WERBOT_SECRET_KEY` or `WERBOT_DATABASE_URL`. Run as many replicas as you need behind an L7 load balancer.

## Configure web

| Variable | Default | Meaning |
| --- | --- | --- |
| `WERBOT_WEB_ADDR` | `:8090` | Listen address. |
| `WERBOT_WEB_API_URL` | required | Internal `http(s)://` address of the server or of its load balancer. |
| `WERBOT_TRUSTED_PROXIES` | empty | CIDRs of the load balancer in front of web, so the client IP comes from its `X-Forwarded-For`. |
| `WERBOT_LOG_LEVEL`, `WERBOT_LOG_FORMAT` | `info`, `json` | As on the server. |
| `WERBOT_METRICS_ADDR` | empty (disabled) | Listen address for `/metrics`. |

```sh
WERBOT_WEB_API_URL=http://werbot-server.internal:8080 werbot-server web
```

Terminate TLS on the load balancer or ingress in front of web. Web removes incoming `X-Forwarded-*` headers and sends the server exactly one `X-Forwarded-For` with the client IP it trusts. A proxied request waits up to 5 s for the connection and 30 s for the response headers; a very large recording replay can hit the 30 s limit (`503`). A long `/mcp` tool call that sends no headers early hits it too: MCP clients should use `WERBOT_PUBLIC_URL/mcp` of the server directly.

`/healthz` and `/readyz` serve the load balancer. On SIGTERM `/readyz` answers 503 and web stops within 10 s. Kubernetes probes: [scaling.md](scaling.md#kubernetes).

## Configure server

- `WERBOT_WEB_EMBEDDED=false`: the server serves only the API, `/api/`, `/healthz` and `/readyz`; UI paths answer 404.
- `WERBOT_WEB_URL` = the public UI address that users open, for example `https://ui.example.com`. Links in emails (invites, password resets) use it, the relay URL of a pool and the install command of the Add gateway page start with it, and the server takes changing browser requests from its origin. Over plain `http://` browsers send no `Sec-Fetch-Site`, so the origin decides: with another address, or a proxy in front of web that changes the `Host` header, every change in the UI gets `403` ([security.md](security.md#cross-origin-requests)).
- `WERBOT_PUBLIC_URL` stays the server address: gateways build the tunnel address from it. They enroll at `--server` (`WERBOT_GATEWAY_SERVER_URL`), and the start command in the UI passes the web domain there ([gateway.md](gateway.md#firewall)).
- Put the subnet of the web replicas into `WERBOT_TRUSTED_PROXIES` of the server. Otherwise audit and IP rules see the address of web, and an "allowed CIDRs" rule denies everyone.
- Open the server HTTP port only to web and the gateways. When applications or cloud consoles sign people in through Werbot, browsers also need `/oauth/` ([idp.md](idp.md)) and `/saml/` ([idp-consoles.md](idp-consoles.md)) on `WERBOT_PUBLIC_URL`. Web proxies both, so the load balancer of that address may send the two paths to web instead of the server.

## WebSocket

The web terminal and the live view ([web-terminal.md](web-terminal.md)) use WebSockets on `/api/terminal` and `/api/sessions/<id>/live`. `werbot-server web` proxies them to the server with no setting. Check these in front of web:

- The load balancer passes `Upgrade` and `Connection` and keeps idle connections at least 60 seconds ([scaling.md](scaling.md#websocket-streams)).
- The server accepts a WebSocket only when its `Origin` equals the origin of `WERBOT_WEB_URL`; any other `Origin` gets `403`. Serve the UI from that one origin. A UI reachable at several origins is not supported.
- The handshake has the 30 s response-header wait of any proxied request; after it the connection lasts as long as the session.

## Failures

- The server is down or times out: web answers `503` with `{"code":"unavailable","message":"api unavailable"}` (on `/api/`: `text/plain` `api unavailable`), and the UI offers a retry. Each such request adds to `werbot_web_upstream_errors_total` and logs `upstream error`; a request the browser cancels is not counted.
- `/readyz` of web does not depend on the server, so the load balancer keeps the UI in rotation while the API is down.
- A load balancer between web and the server that answers `502` or `504` looks the same to the UI: "unavailable".

## CSP extensions

Every UI response carries a `Content-Security-Policy` that allows scripts and frames only from the UI's own origin. A UI build that needs another origin on some pages, for example for a captcha widget, puts a `csp.json` into the root of the build (`web/static/csp.json` in the sources):

```json
[
  {
    "prefix": "/signup",
    "script-src": ["https://widget.example.com"],
    "frame-src": ["https://widget.example.com"]
  }
]
```

- `prefix` matches `^/[a-z0-9/-]*$` and has no slash at the end. The entry applies to that path and to the paths below it: `/signup` and `/signup/verify`, not `/signupx`; `/` is the start page alone. A path with the prefix in upper case or encoded, or one that leaves the prefix through an encoded `..`, gets the base policy. When several entries match, the first one applies.
- `script-src` and `frame-src` are optional lists of origins, at most 4 each, that match `^https://[a-z0-9.-]+(:[0-9]{1,5})?$`: no wildcards, paths or keywords such as `'unsafe-inline'`. They are added to the policy of the matching pages; `'self'` stays. No other directive can be changed.
- The file has at most 8 entries. All other pages, and every page of a build without the file, keep the base policy.
- `werbot-server web` reads the file at start, and so does `werbot-server server` unless `WERBOT_WEB_EMBEDDED=false`. An invalid file, including one with an unknown field, stops the start with `httpserver: invalid csp.json: <reason>`.

The browser takes the policy from the page it loaded last, and navigation inside the UI loads no page. So links to and from such a prefix need a full page load: put `data-sveltekit-reload` on them, and in code use `location.assign` instead of `goto`. Without it the widget is blocked on the way in, and the wider policy stays in force on the way out.

## Usage page

**Organization, Usage** (`/settings/usage`, owners and admins) shows the people and agents active in the last 30, 90 or 365 days and the limits of the organization's plan. When the active people or agents reach their limit, owners and admins see a warning banner on every page. What counts and what a limit stops: [usage.md](usage.md).

## Versions

The UI compares its version with the server version and shows a banner when they differ. Upgrade web and the server together: [upgrading.md](upgrading.md#upgrade-a-cluster).

## Example

The `web` service (two replicas behind nginx) of `deploy/docker-compose.cluster.yaml`: [scaling.md](scaling.md#cluster-example).
