# Application presets

A preset prepares a `site` resource ([apps.md](apps.md)) for one application: how users sign in to it, which paths are dangerous, which answer fields are secret and, for a cloud API, how many requests it takes. The gateway checks every request of a site by its class, with or without a preset. This page covers the 21 built-in presets, the classes and approvals of requests, masking for agents, request budgets and the settings each application needs on its own side.

The settings of applications on this page come from their documentation. The tests of Werbot use stand-ins, not the applications themselves, so try the sign-in on your version before you rely on it. "Not verified by Werbot" marks what could not be confirmed there either.

## Choose a preset

1. Give the gateway pool an [apps domain](apps.md#apps-domain). Applications open in the browser under it.
2. Open **Resources**, create a resource in that pool and pick the application under Applications or Clouds. Its name becomes the subdomain, so it must be one DNS label; otherwise set `slug`.
3. Set the credential on the **Credentials** tab where the table names one, then the role rules and connection settings on the **Settings** tab.
4. Give the users or their teams a binding to the resource, on its **Access** tab. For a cloud preset, make sure that somebody else can [approve](#approvals) their requests.
5. [Set up the application](#set-up-the-application).
6. Open the application from the **Applications** card of the dashboard.

In the API a preset is the field `preset` in the configuration of a resource of type `site`; `ListResourceTypes` lists the presets with `preset_id` `builtin:<name>`.

| Preset | Application | Sign-in | Credential of the resource | Default port | Needs |
| --- | --- | --- | --- | --- | --- |
| `grafana` | Grafana | JWT | none | 3000 | 12.4.10, 13.0.8, 13.1.5, 13.2.1 or later in the same line |
| `kibana` | Kibana | JWT | `headers`: `ES-Client-Authentication` | 5601 | 8.2, Elastic Platinum |
| `jenkins` | Jenkins | JWT | none | 8080 | the `jwt-auth` plugin |
| `grafana-proxy` | Grafana (auth proxy) | header | none | 3000 | as `grafana` |
| `gitea` | Gitea, Forgejo | header | none | 3000 | |
| `sonarqube` | SonarQube | header | none | 9000 | |
| `pgadmin` | pgAdmin | header | `headers`: `X-Pgadmin-Webserver-Secret` | 80 | 9.18 |
| `netbox` | NetBox | header | none | 8080 | |
| `opensearch-dashboards` | OpenSearch Dashboards | header | none | 5601 | |
| `portainer` | Portainer | token | `headers`: `X-API-KEY` | 9443 | |
| `rancher` | Rancher | token | `api_key` | 443 | |
| `proxmox` | Proxmox VE | token | `headers`: `Authorization` | 8006 | |
| `prometheus` | Prometheus | token | `basic` | 9090 | |
| `headlamp` | Headlamp | token | `api_key` | 4466 | |
| `digitalocean` | DigitalOcean API | token | `api_key` | 443 | |
| `hetzner` | Hetzner Cloud API | token | `api_key` | 443 | |
| `grafana-oauth`, `portainer-oidc`, `rancher-oidc`, `argocd`, `harbor` | Grafana, Portainer (Business), Rancher, Argo CD, Harbor | OIDC | none | 3000, 9443, 443, 443, 443 | an OIDC client; Grafana as `grafana` |

- **JWT**: the gateway sends the signed identity token of the user ([apps.md](apps.md#identity-for-the-application)), whether `jwt` is on or not. The application verifies the signature.
- **Header**: the gateway names the user in a request header that the application trusts. Read [Header sign-in](#header-sign-in) first.
- **Token**: the gateway adds one credential to every request. All users share one identity in the application; only the query log of Werbot tells them apart.
- **OIDC**: the application uses Werbot as its OpenID Connect provider and signs people in with their Werbot account. Create the client on the resource and enter it in the application: [idp.md](idp.md).

The form fills in the address: the fixed one of a cloud API, else the scheme and port, to which you add the host. The preset does not enforce the address. When you enter another one the form says so, because the credential goes to the address you enter. The version and edition are a reminder; Werbot does not check them.

The web form keeps the preset of a saved resource; only the API changes it. A change ends the open sessions of the resource with `access_revoked` once the gateway has the new snapshot, and the next request opens a new session. For a moment a request can get `503 werbot: gateway is not ready, try again later`.

## Request classes

Each request of a site is the action `site.query` and gets one class:

1. The first rule of the preset that matches the method and the path decides.
2. Without a match `GET`, `HEAD` and `OPTIONS` are `read`; every other method and every WebSocket upgrade is `write`.
3. A request that cannot be judged is `opaque`: a query that does not parse, an operation text over 1 MiB, a method not in upper case, a path with `;` on a preset that has rules, or a body field a rule needs and cannot read.

| Presets | Class `admin` |
| --- | --- |
| `grafana`, `grafana-proxy`, `grafana-oauth` | `/api/admin/**`, `/api/datasources/proxy/**`, `/api/serviceaccounts**` |
| `kibana` | `/api/security/**`, `/internal/security/**`, the same below `/s/<space>` |
| `jenkins` | `/script/**`, `/scriptText/**`, at any depth, and `/manage**` |
| `gitea` | `/api/v1/admin/**`, `/admin/**`, `/-/admin/**` |
| `portainer` | `/api/endpoints/*/kubernetes/**` |
| `rancher` | `/v3/tokens**`, `/k8s/clusters/**` |
| `headlamp` | `/clusters/**` |

`*` stands for text without `/`, `**` for any text. Rules of `admin`, `secrets` and `destructive` ignore letter case and a trailing `/`, and `/admin/**` covers `/admin` itself. The other presets have no path rules, except the [clouds](#digitalocean-and-hetzner). The default ports of Jenkins, Rancher, Headlamp, Argo CD and Harbor, the Jenkins, Rancher and Headlamp paths, the Kibana space prefix and the Kubernetes path of Portainer are not verified by Werbot. `secrets` and `destructive` exist only in the cloud presets: on any other site, with or without a preset, a `DELETE` is `write`, so restrict it there with a rule on `write`. A path that no rule names keeps the class of its method, so a rule that misses a path never gives an agent more than reading requests (`GET`, `HEAD`, `OPTIONS`).

Rules start at the root of the resource. When the application runs under a sub-path (`https://tools.example.com/grafana`), put that path into the upstream URL; otherwise every request misses the rules.

What the classes do:

- **People** may send every request their binding allows. [Command rules](policies.md#command-rules) with `deny` or `approval` restrict them by class. A rule on `admin` or `destructive` must list `opaque` too, or a request that cannot be read passes it.
- **Agents** send `read` requests only by default ([Agents](#agents)); a command rule can open more classes.
- [Class overrides](policies.md#class-overrides) are for shell commands and do not change the class of a request.

A request the policy refuses gets `403` with a JSON body: `error`, `classes` and, when there is an approval, `approval_id` and `approval_url`. It never reaches the application.

### WebSocket messages are not checked

The policy decides the request that opens a WebSocket. After that the gateway passes the messages in both directions without checking or masking them, for people and agents. A rule on `write`, an approval or a masked field has no effect on what is sent inside. The messages of a gRPC call are not checked or masked either.

Every WebSocket is `write`, the one of Grafana Live (`/api/live/ws`) too. People can open it unless a rule on `write` refuses it or asks for an approval. An agent with a [token](apps.md#ci-and-agents) opens one only when a rule gives it `write`, and then sends its messages with the rights it has in the application (`http_request` opens no WebSocket). To give agents `write` but no WebSocket:

- Turn off **Allow WebSocket** (`allow_websocket`) on the resource. The web form turns it on for a new site. Without it every upgrade gets `403 werbot: websocket is not allowed`, for people too, and their live panels stop. Sessions that are already open keep the old setting until they end.
- Or refuse it to agents only, with a custom policy. It applies to the next request of an open session:

```cedar
@message("Agents open no WebSocket")
forbid (principal is Werbot::Agent, action == Werbot::Action::"site.query", resource)
when { context.is_websocket };
```

Neither closes a WebSocket that is already open: [end its session](web-terminal.md#terminate).

### Checked requests

As long as no rule can refuse a person on the resource and its upstream URL has no path, the gateway forwards the path as the browser sent it. With a path in the upstream URL the first point below always holds. Once a command rule, a custom policy or the approval of a preset can apply, and always for agents, every request is checked, and that changes some details:

- The path must have one reading. An encoded separator (`%2F`), a backslash, a control character or a double-encoded character is `400 werbot: ambiguous path`. The application gets the canonical path. An application that uses such paths stops working for people as soon as the first rule covers it.
- Headers that name another method or path (`X-HTTP-Method-Override`, `X-HTTP-Method`, `X-Method-Override`, `X-Original-URL`, `X-Rewrite-URL`) are removed.
- An approved request goes out with its query sorted by key, as the approvers saw it.

A rule that is added while a session is open applies to its next request.

### Custom Cedar

A custom policy on `site.query` can read, besides the common [context](policies.md#custom-cedar):

| Key | Value |
| --- | --- |
| `method`, `host` | As sent. |
| `path` | The canonical path without the query. `raw_path` is the path as sent. |
| `query_keys` | The names of the query parameters, without their values. |
| `content_type`, `content_length` | The media type in lower case; the length, `-1` when it is unknown. |
| `is_websocket`, `grpc_method` | A WebSocket upgrade; the path of a gRPC request, else `""`. |

```cedar
@message("Billing is closed to agents")
forbid (principal is Werbot::Agent, action == Werbot::Action::"site.query", resource)
when { context.path like "/billing*" };
```

`context.path` keeps the letter case and the trailing `/` of the request, and `like` compares exactly. If the application ignores them, a policy on one spelling misses the others; name each spelling, or restrict the class.

`context.kind` is `http` in the browser and with a token, `stream` through `werbot connect` and `http_request`.

Werbot fills these keys only when a gateway decides a real request. [Testing a command](policies.md#testing-a-command), policy simulation, the classes in `list_resources` and the steps of `propose_plan` use empty values (`""`, `0`, `false`, no query names) and `context.kind` `stream`. Their result can differ from the gateway's in both directions when a custom policy reads the request, so test such a policy with a real request.

In the test box, write a request as `<METHOD> <path>?<query>`, for example `DELETE /v2/droplets/1`.

## Approvals

A preset can ask for an approval by class (`preset:approval` in the reasons): `digitalocean` for `destructive` and `opaque`, `hetzner` for `destructive`, `secrets` and `opaque`. No command rule is needed, and none removes it. A command rule with `approval` works the same way on any site.

The [approval policies](jit.md#approval-policies) that match name the approvers; without one the owners and admins decide. Nobody approves their own request. The sponsor of an agent decides the agent's request only while no other approver can, and never when a matching approval policy sets `four_eyes` or has an approval rule of an Enterprise module ([agents.md](agents.md#command-approvals)). In an organization with one owner and nobody else who may approve, every request of that owner that needs an approval fails at once, so with a cloud preset they can delete nothing. Before you use a cloud preset, make a second person an owner or admin, or name them as an approver in an approval policy. To refuse an agent's request that only its sponsor could decide, set `four_eyes` in a policy with `all_agents` among its requesters.

- **A person's request waits.** The browser shows the page as loading until an approver decides, at most `command_approval_ttl` (5 minutes by default). Then the answer comes, or `403 werbot: approval denied` or `403 werbot: approval timed out`. A proxy or a client with a shorter timeout cuts the wait: raise its read timeout above `command_approval_ttl`. When the access is taken away while the request waits (revoked, terminated, or a change of the resource's preset), the request ends without an answer and nothing is sent.
- **An agent's request does not wait.** It gets `403` with `approval_id` and `approval_url` at once and sends the same request again after the approval. With the presets alone no agent gets that far: the baseline forbids `destructive` and `secrets`, which no approval lifts, and gives no `opaque`. An agent can ask for an approval only where a command rule covers the class (`write`, `admin` or `opaque`): a rule with `approval`, or on a cloud preset one with `allow` on `opaque`.
- **One approval covers one operation**: the method, the path, the query with its values and the SHA-256 of the body. The approvers see this text. For 10 minutes after the decision the same person, or the same agent run, can send the same request to the same resource any number of times without a new approval, also when the approval came after the person had closed the page. An approved [plan](jit.md#plan-approvals) covers its `request` steps in the same way until the plan ends, up to 1 hour.
- **The text is shown and stored as sent.** Werbot hides only the credential of the session in it. Do not put secrets in a query.
- **Size.** The gateway reads the body for the approval: over 1 MiB the request is `413 werbot: request body too large for policy check (1 MiB)`. Uploads therefore fail under an `approval` rule on `write`. An operation text over 16 384 bytes cannot be approved.
- **When no approval can be asked for**, nothing is sent. A gateway that cannot reach the server answers `503 werbot: approval unavailable, try again later`. When the server refuses the request, usually because nobody could approve it, a person gets `403 werbot: approval denied` at once, although nobody decided; an agent gets the `503`.

## Header sign-in

With `grafana-proxy`, `gitea`, `sonarqube`, `pgadmin`, `netbox` and `opensearch-dashboards` the application believes a header. Whoever can reach the application past the gateway can write that header and be any user. The application must therefore accept connections from the gateways of the pool only: bind it to a private network and close its port to everything else in the firewall.

- Saving such a resource needs the confirmation **The application is reachable only through the gateway** (`header_sso_ack`).
- The gateway removes every copy of these headers that the client sends, in any letter case and with `_` for `-`, from the trailers too, and sets them from the session.
- The user name is the Werbot login. A session whose login is not printable ASCII does not open.
- The credential of the resource must not set one of the user or role headers of the preset; no session opens with such a credential. For a fixed role use role rules.
- The header carries the login of the Werbot user, and the application opens its account with that name. Rename or disable the built-in administrators of the application first: a person chooses the login when they accept the invitation, or Werbot makes it from the first part of their email at a sign-in through an identity provider. A new user cannot get `admin`, `administrator` or `root`: setup and the invitation refuse them, and an identity provider or SCIM gives `admin-2` instead. Users who had such a login before keep it ([how to find them](upgrading.md#stricter-approvals-logins-and-agent-runs)). Werbot reserves no other name, so a member can still have the login of another local account of the application. A login does not change, but it is free again after its user is deleted: remove the account in the application too when somebody leaves.

Some applications can check where the header comes from:

| Check | Presets | What to do |
| --- | --- | --- |
| Shared secret | `pgadmin` | Store the secret as a `headers` credential. Without it no session opens. |
| Address list | `grafana-proxy`, `opensearch-dashboards` | List the addresses of the gateways in the application, then tick **The application accepts the header from the gateway addresses only (set this in the application)** (`header_sso_allowlist`). |
| None | `gitea`, `sonarqube`, `netbox` | Only the network protects the application. |

Without a check the resource has the badge **Header SSO unverified** (`header_sso_unverified` in the API), and each `app.open` audit event records it. The badge follows your configuration; Werbot does not test the application.

### Roles

`grafana` and `grafana-proxy` (`Viewer`, `Editor`, `Admin`), `netbox` and `opensearch-dashboards` (printable ASCII, at most 64 characters, no space at an end) take a role from Werbot. Role rules on the **Settings** tab (`role_rules`, at most 32) give the members of a team a role; the first rule that names one of the user's teams wins. Without a match Grafana gets `Viewer`, and NetBox and OpenSearch Dashboards get no role header.

The five OIDC presets take role rules too, with any role name. The role goes to the application in the claim `groups` of the ID token, never in the identity token of the gateway. Without role rules the claim has the team names; with role rules and no match it is empty ([idp.md](idp.md#groups-and-roles)). A changed role reaches the application at the next sign-in there.

When a user's role changes, because they join or leave a team or a rule is edited, their open sessions on a header preset end with `access_revoked`, and the next request opens a session with the new role. With `grafana` the session stays open and the next token carries the new role, within 5 minutes.

## Set up the application

The five OIDC presets are on their own page: [idp.md](idp.md#applications).

Replace `https://werbot.example.com` with your `WERBOT_PUBLIC_URL` and `<resource id>` with the id of the resource.

**Grafana, JWT** (`grafana`). Recommended over the auth proxy, because Grafana verifies a signature.

```ini
[auth.jwt]
enabled = true
header_name = X-Werbot-Jwt-Assertion
jwk_set_url = https://werbot.example.com/oauth/keys
expect_claims = {"iss": "https://werbot.example.com", "aud": "urn:werbot:resource:<resource id>"}
username_claim = sub
role_attribute_path = role
role_attribute_strict = true
auto_sign_up = true
url_login = false
```

Keep `expect_claims`: it is what ties the token to this resource.

Keep `sub`, the Werbot user id, as the user name: members change their email themselves and Werbot does not check a new one, so an account found by email can belong to somebody else. For the same reason the example has no `email_claim`; it needs no `jwt_claims`. That Grafana works without `email_claim` is not verified by Werbot.

**Grafana, auth proxy** (`grafana-proxy`).

```ini
[auth.proxy]
enabled = true
header_name = X-WEBAUTH-USER
headers = Role:X-WEBAUTH-ROLE
whitelist = 10.0.0.5, 2001:db8::5/128
```

`whitelist` holds the addresses of the gateways and not `127.0.0.1`. Write IPv6 entries with a prefix length: older versions read an entry without one as a whole `/32` (CVE-2026-33376). The minimum versions of the catalogue fix a session takeover in the auth proxy (CVE-2026-14199). Later patches fix other faults, so run the latest patch of your line.

**Kibana** (`kibana`). The JWT realm of Elasticsearch verifies the token, which goes out as `Authorization: Bearer`, so `pass_authorization` must stay off. In the realm set the issuer to `WERBOT_PUBLIC_URL`, the audience to `urn:werbot:resource:<resource id>`, the key set to `<WERBOT_PUBLIC_URL>/oauth/keys`, the signature algorithm to `ES256`, `client_authentication.type` to `shared_secret` and `claims.principal` to `sub` (the user id). Do not use `email`: members change it themselves. A user has no rights yet: give the realm's users roles with role mappings in Elasticsearch, or with `authorization_realms`. To map by team, add `groups` to `jwt_claims` and set `claims.groups` to `groups`. The credential is `{"ES-Client-Authentication": "SharedSecret <secret>"}`, with the word `SharedSecret` in front. That Kibana passes the token on to Elasticsearch for its pages is not verified by Werbot. Without a Platinum license use a `site` without a preset and a `headers` credential `{"Authorization": "ApiKey …"}`: all users then share one account, and no path has the class `admin`.

**Jenkins** (`jenkins`). Set the header name in the `jwt-auth` plugin to `X-Werbot-Jwt-Assertion`. The plugin has had no change since July 2023, and its settings allow tokens without a valid signature: turn the signature check on, with the keys at `<WERBOT_PUBLIC_URL>/oauth/keys`, take the user name from the claim `sub`, and keep Jenkins reachable from the gateways only. Not verified by Werbot.

**pgAdmin** (`pgadmin`).

```python
AUTHENTICATION_SOURCES = ['webserver']
WEBSERVER_REMOTE_USER_FROM_HEADER = True
WEBSERVER_TRUSTED_PROXIES = ['10.0.0.5']
WEBSERVER_SHARED_SECRET = '<secret>'
WEBSERVER_SHARED_SECRET_HEADER = 'X-Pgadmin-Webserver-Secret'
```

pgAdmin must read the user from the header `X-Remote-User`; the setting that names this header is not verified by Werbot. The credential is `{"X-Pgadmin-Webserver-Secret": "<secret>"}`. The form starts with `http` on port 80, where the secret crosses the network between gateway and pgAdmin unencrypted: use `https`, or a network only these two share.

**Gitea, Forgejo** (`gitea`). Turn on `ENABLE_REVERSE_PROXY_AUTHENTICATION`; the header is `X-WEBAUTH-USER`. The trusted-proxy setting of Gitea does not restrict this header.

**SonarQube** (`sonarqube`). Set `sonar.web.sso.enable=true`; the header is `X-Forwarded-Login`.

**NetBox** (`netbox`). Set `REMOTE_AUTH_ENABLED = True` and, for role rules, `REMOTE_AUTH_GROUP_SYNC_ENABLED = True`; without it NetBox ignores the group that Werbot sends. The headers are `Remote-User` and, with a role rule, `Remote-User-Group`, which match the NetBox defaults `HTTP_REMOTE_USER` and `HTTP_REMOTE_USER_GROUP`. Gunicorn 22 and later drop header names with `_`; the gateway sends dashes.

**OpenSearch Dashboards** (`opensearch-dashboards`). Use proxy authentication with the headers `x-proxy-user` and `x-proxy-roles`, and name the gateways in `internalProxies`, one regular expression for their addresses with escaped dots: `10\.0\.0\.5|10\.0\.0\.6`.

**Portainer**: `{"X-API-KEY": "<key>"}`. **Proxmox VE**: `{"Authorization": "PVEAPIToken=<user>@<realm>!<token id>=<secret>"}`; its consoles refuse API tokens.

## DigitalOcean and Hetzner

People use the vendor's CLI through a local port ([connect.md](connect.md#cloud-clis)); the cloud token stays on the gateway and the client sends the token of the local port.

| Class | `digitalocean` | `hetzner` |
| --- | --- | --- |
| `secrets` | `GET` of a cluster's `kubeconfig` and `credentials`, of database users and of the registry's `docker-credentials`; creating a database user and resetting its password | server actions `reset_password`, `enable_rescue`, `request_console` |
| `destructive` | every `DELETE`; droplet actions `rebuild`, `restore`, `password_reset`; changing a firewall or its rules; adding an SSH key | every `DELETE`; server actions `rebuild`, `reset`, `poweroff`, `change_type`, `change_protection`, `attach_iso`, `create_image`; firewall actions `set_rules`, `apply_to_resources`, `remove_from_resources` |
| `read`, `write` | the rest, by method | the rest, by method |
| Needs an approval | `destructive`, `opaque` | `destructive`, `secrets`, `opaque` |
| Masked for agents | `password`, `root_password`, `client_key_data`, `token`, `kubeconfig`, `uri`, `auth`, `secret_key` | `root_password`, `password`, `wss_url` |
| Budget | 250 requests a minute and 5000 an hour | 3600 requests an hour |

- A droplet action is judged by the field `type` of its body. The body must be one JSON object sent as `application/json`, not compressed, with the field once; otherwise the request is `opaque` and waits for an approval. A client that omits `Content-Type` therefore asks for approvals.
- On `digitalocean` a person's `secrets` request needs no approval. Add a command rule if it should.
- Hetzner Storage Boxes are served by `https://api.hetzner.com`: create a second resource with the preset `hetzner` and that upstream. It has its own budget. Their actions `reset_password`, `rollback_snapshot` and `update_access_settings` are `destructive`.
- Whether the connection `uri` of a DigitalOcean database holds the password is not verified by Werbot; the field is masked for agents in any case.
- For agents, create a separate resource with a read-only token of the cloud. Then the cloud itself refuses a change, whatever the policy says.

### Request budget

The gateway counts the requests that go out and answers `429 werbot: request budget exceeded` with `Retry-After` before the cloud would. Refused and unapproved requests cost nothing, and a WebSocket costs one. A request that got no answer, or whose client left, is counted.

- The budget belongs to one resource on one gateway instance. Two resources with the same token, several gateways and other users of the token (at Hetzner, of the project) are not counted together, and a restart fills the budget again.
- It starts full and refills evenly. In the first hour of steady use it can let out up to twice the hourly number, so the cloud may answer its own `429` first.
- When a kept connection to the cloud breaks before the answer, the gateway may send a `GET`, `HEAD`, `OPTIONS` or `TRACE` again by itself, and any request without a body that has the header `Idempotency-Key` or `X-Idempotency-Key`, an approved one too. The budget counts it once, but the cloud may get it twice.
- A `429` is logged as an allowed request with status 429 and counts toward the `max_queries` of an agent. An approval stays good for the retry.

## Agents

An agent reaches the sites its sponsor reaches and sends `read` requests by default, with `http_request` ([agents.md](agents.md#http_request)) or a token ([apps.md](apps.md#ci-and-agents)). It uses the resource's own credential; a site has no separate read-only credential, so the check of the requests is what holds it to reading. That check ends where a WebSocket begins: its [messages are neither checked nor masked](#websocket-messages-are-not-checked). An agent opens one only by a rule on `write`.

- In an application with JWT or header sign-in the agent acts as its sponsor, with the sponsor's role. The JWT also names the agent and the run; a header does not. Widen its classes with care.
- A `GET` that changes something in the application is `read` for Werbot. Deny such paths with a custom policy.

### What agents do not see

- **Secret fields of the preset** become `"[masked]"` at any depth, in any letter case, whatever the organization's [output masking](policies.md#output-masking) says. They are found by name in JSON only.
- **The credential of the resource and the identity token** become `[masked]` in response headers, and in bodies while the organization masks agent output. A renewed cookie of a `cookie` credential is masked too, for people as well ([apps.md](apps.md#credentials)). A value of 1 to 3 bytes stays readable in bodies. In headers it is replaced wherever these bytes occur, except a value of a `headers` or `cookie` credential, which stays readable there too.
- **Values that look like secrets** are masked in bodies as in command output, while the organization masks agent output.

To be masked, an answer is read whole: at most `max_result_bytes` of the agent (1 MiB by default), scripts and style sheets included, else `502 werbot: response exceeds agent limit of <n> bytes`. The answers a session holds at one time share 64 MiB and count as their bytes arrive; one that does not fit gets `502 werbot: response exceeds the output filter buffer`. Several large answers that arrive together can therefore all be refused: request them one after another. Nothing of an event stream or another answer without an end reaches the agent before it ends or passes the limit. A compressed, partial or multipart answer is `502 werbot: response format <type> cannot be masked`. JSON that cannot be read becomes `"[masked]"` as a whole, and one broken line does that to a whole NDJSON answer. After a `502` the application may already have carried out a write: check before you repeat it.

What this does not cover:

- In YAML, XML, HTML and event streams the fields of a preset are not found. The kubeconfig of DigitalOcean is such a text; its class `secrets` keeps agents away from it.
- Images, archives and other binary content pass unchanged.
- WebSocket and gRPC frames are not masked. An agent gets them on a `site` without secret fields where a rule allows the request, by default nowhere. An application that repeats its credential in a frame shows it to the agent.
- An encoded form or a part of the credential (for `kibana` the secret without the word `SharedSecret`), several cookies in one `Set-Cookie` line, and an identity token from before its last renewal (valid for a minute at most) are not recognized.
- `ETag` and digest headers still describe the original body.

People see the answers unmasked except for such a renewed cookie, also with `mask_output = all`. The query log keeps no answers; with `log_bodies` it keeps request bodies with the preset's secret fields masked, for everyone.

## What Werbot does not check

- Some applications let a form field or a query parameter name another method. The class is that of the method the request was sent with, usually `write`: list `write` in a rule that must stop deletions there.
- Only the droplet action of `digitalocean` is judged by its body. Elsewhere an operation that is named in the body (GraphQL, RPC over `POST`) has the class of its path and method.
- Under a PII rule (Enterprise) a site shows text, JSON, images and fonts. Live views and other formats are refused, so parts of a web interface may not work. The filter does not look inside a picture: a scan, a chart or the metadata of an image can show personal data ([gateway.md](gateway.md#output-filters)).
