# Gateways

A gateway is the bastion users connect to. This guide covers pools, enrollment, instances, the firewall, connections and limits. Variables and flags: [configuration.md](configuration.md#gateway-werbot-server-gateway).

## How it works

- Users connect by SSH straight to a gateway (port `2222`), or through the server when the [relay](#relay) is on. The gateway opens the session to the resource.
- Each gateway instance holds one outbound mTLS connection (the tunnel) to the server. The server never connects to a gateway and needs no route to the resource network.
- A gateway in the UI is a **pool**. A resource belongs to exactly one pool. Every `werbot-server gateway` process is an **instance** of a pool, and all instances of a pool share one SSH host key.
- The gateway gets credentials per session from the server and does not cache them. Without the server, new sessions are refused with `Gateway is not ready, try again later` and that SSH connection closes after 30 s; running sessions continue (relayed ones end with the server, see [Relay](#relay)). After a minute they end, too, when the server is there but [waits for the confirmation of the installation](failure-modes.md#gateways-and-sessions-while-the-installation-waits).
- A credential can be a reference (`vault://` or the scheme of another store kind) instead of a value: the gateway then reads the value itself from the organization's secret store, once per session (once more when the target refuses the value: [rotation](connectors.md#secret-store-references)). Each instance holds its own store token in memory and renews it; it does not log in per session ([vault.md](vault.md), [connectors.md](connectors.md#secret-store-references)). It proves who it is to a store with a [workload identity](#workload-identity).
- `werbot-server server --with-gateway` runs an instance of the system pool `local` inside the server process ([Embedded gateway](#embedded-gateway)).

## Firewall

| From | To | Port | Purpose |
| --- | --- | --- | --- |
| Users | Gateway | TCP `2222` (`WERBOT_GATEWAY_SSH_ADDR`) | SSH sessions. Not needed for a pool that is reached through the relay only. |
| Users | Server or web | HTTPS (`WERBOT_WEB_URL`) | SSH sessions through the relay ([Relay](#relay)). |
| Gateway | Server or web | `--server` / `WERBOT_GATEWAY_SERVER_URL` (HTTPS) | Enrollment. The start command in the UI passes the UI address: the server, or the `werbot-server web` domain, which proxies enrollment to the server. |
| Gateway | Server | TCP `8443` (`WERBOT_GATEWAY_ADDR`) | Tunnel, mTLS. TCP passthrough only: a proxy must not terminate TLS, and the external port must equal the port of `WERBOT_GATEWAY_ADDR`. |
| Gateway | Resources | Their SSH, Telnet, TCP or UDP ports, and the HTTPS port of a Kubernetes API server | Sessions and health checks. |
| Gateway | Secret stores | Port of the store `address` (and the fixed login hosts of a cloud store kind) | Credential references and store health checks ([vault.md](vault.md#network-and-tls)). |
| Secret store with a JWT login | Server | Port of `WERBOT_PUBLIC_URL` | The JWKS `<WERBOT_PUBLIC_URL>/oauth/keys` ([vault.md](vault.md#jwt), [Workload identity](#workload-identity)). |
| Monitoring | Gateway | Port of `WERBOT_GATEWAY_HTTP_ADDR`, when set | `/readyz` and `/metrics`. Never open it to users. |

The gateway listens only on the SSH port and, when set, `WERBOT_GATEWAY_HTTP_ADDR`. The tunnel address is `https://<host of WERBOT_PUBLIC_URL>:<port of WERBOT_GATEWAY_ADDR>`, so `WERBOT_PUBLIC_URL` of the server must be a name or IP the gateway host reaches, not `localhost`. A gateway saves the tunnel address when it enrolls (`tunnel_url` in `gateway.json`) and does not read it again, so after you change `WERBOT_PUBLIC_URL` or the port of `WERBOT_GATEWAY_ADDR`, every enrolled gateway keeps dialing the old address until you remove its saved identity and enroll it with a new join token ([Connect a gateway again](failure-modes.md#connect-a-gateway-again)). The server needs a step before its start with the new address too: [Move the installation or change its address](failure-modes.md#move-the-installation-or-change-its-address).

The tunnel shares that host name with the UI, so the name must resolve straight to the server, not to a TLS-terminating proxy. Behind Cloudflare set its DNS record to DNS only (grey cloud) and terminate TLS on your own proxy ([install.md](install.md#remote-access)). Otherwise enrollment works, but the instance stays offline and logs `tunnel: stream failed … x509: certificate signed by unknown authority`.

## Enroll a gateway

Owners and admins manage pools on the **Gateways** page.

1. **Add the pool.** Click **Add gateway**, enter a pool name and click **Create pool**. The page prints a command for Linux, Docker and Kubernetes with a token for one gateway ([gateway-install.md](gateway-install.md)). The first pool of an organization (a created one or the system pool `local`) is assigned to resources without a pool, except cloud consoles (`gcp_console`, `azure_portal`), which never use a gateway ([idp-consoles.md](idp-consoles.md)). With more than one pool, the resource form shows a pool select.
2. **Create a join token** for several instances or a Compose file. In the pool click **Create join token** and set **Expires in** (hours, 1 to 8760, default 24) and **Max uses** (1 to 1000, default 10). The UI shows the token `wjt_…` once, inside the start command `WERBOT_GATEWAY_JOIN_TOKEN=<token> werbot-server gateway --server <UI address>`. It is not shown again.
3. **Start an instance on each host.** With Docker Compose:

   ```sh
   export WERBOT_VERSION=v1.3.1   # the server's version
   mkdir werbot-gateway && cd werbot-gateway
   curl -fsSLO https://raw.githubusercontent.com/werbot/werbot/$WERBOT_VERSION/deploy/docker-compose.gateway.yaml
   cat > .env <<EOF
   WERBOT_VERSION=$WERBOT_VERSION
   WERBOT_GATEWAY_SERVER_URL=https://werbot.example.com
   WERBOT_GATEWAY_JOIN_TOKEN=wjt_...
   EOF
   chmod 600 .env
   docker compose -f docker-compose.gateway.yaml up -d
   ```

   Or with the [binary](install.md#binary): `WERBOT_GATEWAY_JOIN_TOKEN=wjt_... werbot-server gateway --server https://werbot.example.com`. The flag `--join-token` also works, but it shows the token in `ps` output and shell history.
4. **Check the pool.** The host appears as an instance with hostname, IP, version, enrollment time and certificate expiry. It is online while its last heartbeat (every 15 s) is less than 45 s old.

One token enrolls new instances until it expires or reaches **Max uses**. Revoke it after the rollout (the row menu, **Revoke**; a revoked, expired or used-up token shows its state instead of the menu); the risks are in [security.md](security.md#gateway-join-tokens). A wrong, expired, revoked and exhausted token give the same refusal; the gateway then fails with `invalid join token`. After enrollment the instance no longer needs the token: delete the `WERBOT_GATEWAY_JOIN_TOKEN` line from `.env`.

The token ends with the fingerprint of the server CA. The gateway checks it before it writes any file and stops on `enroll: CA fingerprint mismatch: server CA does not match the join token`.

`WERBOT_GATEWAY_SERVER_URL` must be `https://` (a loopback host may use `http://`). Enrollment sends the join token and receives the pool's private SSH host key, so never use `--insecure-enroll` across hosts or networks you do not control. The [cluster example](scaling.md#cluster-example) uses it only on the private `edge` network of one host.

## Instances and the data volume

The data directory (`WERBOT_GATEWAY_DATA_DIR`; in `docker-compose.gateway.yaml`, project `werbot-gateway`, the directory `gateway-data` in the volume `werbot-gateway_gateway-data`, which is mounted at `/var/lib/werbot`) holds the instance identity (`gateway.json`, `gateway.key`, `gateway.crt`, `ca.crt`), the pool host key `ssh_host_ed25519_key` and the recording spool `spool/`. A restart with the same volume needs no token.

- **Lost volume.** Enroll again with a valid token. The host becomes a new instance with the same host key (the key belongs to the pool). Unsent recording chunks are lost, and those recordings fail `Verify`.
- **One process for each data directory.** Never start a second gateway on a copy of it. Both would be the same instance, and each would report only its own sessions: the server then ends and opens the sessions of both again with every heartbeat, about 8 events a minute for each session.
- **Old instance.** Delete it in the UI (**Delete instance**) or wait: instances whose certificate expired more than 24 h ago are deleted automatically.
- **Retire a host.** Click **Delete instance** while the gateway runs, then stop it. The dialog says how many sessions the instance runs. They end first, and their ends and recordings reach the server; then the tunnel closes. The host must enroll again to come back.

### What a removal does

**Delete instance** and **Delete pool** do the same for one instance and for all instances of a pool at once. A pool that still serves resources is refused before any session ends.

1. The instance takes no new session. A person who connects reads `Gateway is not ready, try again later`; web terminals and the relay use the other instances of the pool.
2. The server asks the gateway to end its sessions (`terminated`) and waits for their ends and recordings, up to 8 seconds. It does not wait for a gateway that it has not heard for 45 seconds.
3. The instance is deleted, also when something is missing. The whole removal takes less than 10 seconds. The past sessions stay, but lose their instance; when that takes longer (from several hundred thousand sessions on), nothing is deleted, the answer is `the gateway has very many past sessions, delete it again to go on`, and the next removal goes on where this one stopped. A pool with so many can take longer. `sessions_unconfirmed` in the answer of `DeleteGatewayInstance` and `DeleteGateway` is how many sessions had not sent their end or their recording. It includes sessions that ended up to a day before and whose recording still waits on the gateway, for example because the storage did not answer. The events `gateway.instance.delete` and `gateway.delete` have it too, beside `sessions`, how many there were. The server ends these sessions with `gateway_removed`.

When the gateway confirms the end of a session of a [web application](apps.md) or a [cluster](kubernetes.md) in step 2 (`terminated`), its user is also signed out of it, as after a terminate, on the other instances of the pool too. An end with `gateway_removed` signs nobody out. The browser signs in again by itself with the next page while its Werbot session lives; for a cluster, run `werbot kube login` again. Sessions through [`werbot connect`](connect.md) have no such sign-in.

When a removal fails, the instance takes sessions again at once, or after 30 seconds when the server itself stopped.

**A gateway that is offline** hears of its removal when it is back: the server answers `gateway instance does not exist`. It then ends every session with `gateway_removed`, 60 to about 100 seconds after the first such answer. Until then its sessions can go on, for as long as the link is down and until its certificate expires (up to 24 hours) at the latest, although the list shows them as over. No other answer or error counts as a removal, for example of a proxy, of a server that restarts or of one without its database. Two things end the sessions earlier, with `policy_stale`: `strict` after about 60 seconds without a link, and, with both lock modes, a server that [waits for the confirmation of the installation](failure-modes.md#gateways-and-sessions-while-the-installation-waits). To be sure at once, stop the gateway on its host.

## Certificates

An instance certificate lives 24 h and is renewed after 16 h. Until the renewed certificate is first used, the previous one stays valid, so a lost renewal reply does not lock the instance out.

A saved identity whose certificate has expired or no longer loads counts as not enrolled. That happens when the instance was offline until its certificate expired (8 to 24 hours, depending on its last renewal) or crashed during a renewal. The next enrollment overwrites it, so a standalone gateway then needs a new join token in `WERBOT_GATEWAY_JOIN_TOKEN`; a spent token fails at start with `invalid join token`. An instance whose certificate expires while running stops with `gateway certificate expired`.

A server that [waits for the confirmation of the installation](failure-modes.md#gateways-and-sessions-while-the-installation-waits) renews no certificates and enrolls no gateways. After a wait of up to 8 hours all gateways come back by themselves, unless the host name has changed or the database is a restored backup.

## Workload identity

A gateway logs in to a secret store without a static key with a workload identity of its pool. Owners and admins see it on **Resources → Secret stores** (panel **Workload identity**, button **Show**; the first call creates the organization's CA) and through `SecretStoreService/GetWorkloadIdentity`: the organization's workload CA (PEM) and, while the server signs workload JWTs, their issuer and JWKS URL. The panel copies the CA and the JWKS document, for stores that take an uploaded key set instead of a URL.

- **JWT.** Signed with the server's OAuth key (ES256), `iss` `WERBOT_PUBLIC_URL`, JWKS `<WERBOT_PUBLIC_URL>/oauth/keys`, valid 5 minutes, `jti` unique. For a `vault` store the claims are those of [vault.md](vault.md#jwt) (`sub` `gateway:<pool_id>/<instance_id>`). For other kinds `sub` is `gateway:<pool_id>`, with the claims `werbot_pool`, `werbot_org` and `werbot_instance`; `sub` cannot be configured (`PoolClaims` in `internal/credential/secretstore_gateway.go`). Bind store roles to `sub` or `werbot_pool`.
- **Audience.** The store's audience setting becomes `aud`. An empty audience, `werbot-api` and any audience equal to or under `WERBOT_PUBLIC_URL` or `WERBOT_WEB_URL` (case and a trailing `/` ignored) are refused with `audience not allowed`, and no token is signed, so a workload JWT never works as a Werbot access token (`AudienceAllowed` in `internal/identity/oauth/audience.go`). Without a server OAuth key no JWT is signed: the panel says so, and JWT login methods are not available.
- **Certificate.** Each organization has one workload CA (ECDSA P-256, 10 years), created on first use; its key is sealed with the [key of the organization](organization-data.md#keys) and never leaves the server. A gateway sends a CSR for a P-256 key it keeps in memory (`workload key must be ECDSA P-256` otherwise) and gets a client certificate valid 1 hour: `CN=gateway:<pool_id>`, `O=werbot:<org_id>`, `OU=<instance_id>`, client authentication only; the CSR's subject is ignored (`IssueWorkloadCert` in `internal/credential/workload.go`). A gateway gets a JWT or a certificate only for a store offered to its pool, and only when the store's login method uses it.
- **Network.** Store clients dial through the gateway, as resource targets: no proxy (`HTTPS_PROXY` has no effect), no redirects, TLS 1.2 or later, roots from `ca_pem`, else the system roots. A store's `ca_pem` covers only its address: the fixed login hosts of a cloud kind (AWS STS and Roles Anywhere, Google STS and IAM Credentials, Entra, Delinea Platform) always use the system roots. A gateway that reaches the internet only through a proxy cannot use cloud store kinds.

## Several instances

Put the instances of one pool behind DNS round-robin or an L4 load balancer with PROXY protocol. Users see one host key on every instance. Balancer rules: [scaling.md](scaling.md#load-balancing); Kubernetes: [scaling.md](scaling.md#kubernetes).

Run the same edition and version on every instance of a pool. Each instance reports the Enterprise modules it initialized in its heartbeat; the pool details list them per instance (**Modules**). When the online instances report different module sets, for example `werbot-server gateway` next to `werbot-server-ee gateway`, the pool is **degraded**: the pool list and the pool details show a badge and the API sets `Gateway.degraded` ([enterprise.md](enterprise.md#mixed-gateway-pools)). Offline instances do not count.

## Enterprise modules

Enterprise modules (`werbot-server-ee`) use these core services on the server and the gateways. They do nothing in `werbot-server` alone.

**Snapshot parts.** A module can add its own data to the policy snapshot of each pool. The server builds the part with the snapshot, in a read-only transaction, each part in its own savepoint. A part that fails (an error, a panic or more than 4 MiB) is left out and listed in `failed_parts`; the server logs `snapshot part failed` with the part name only and counts `werbot_snapshot_part_errors_total{part}`. The rest of the snapshot is still sent. A part is built for every snapshot of its pool, so a slow part delays every policy change of the organization: modules keep their parts cheap.

**Unavailable modules.** A gateway applies the parts and the failed parts of a snapshot before its policy, so a session opened next already sees them; the modules' snapshot callbacks run after the policy, within 5 s together. A new session waits until the callbacks of the snapshot it is allowed by have run, and is refused with `Gateway is not ready, try again later` when they take longer than 5 s; running sessions do not wait for them, and neither does the end of an access that the same snapshot takes away. A module whose part failed keeps its previous part and gets no callback. It, and a module whose callback failed, is unavailable on that instance until a later snapshot succeeds: `werbot_gateway_module_unavailable{module}` is 1 and the heartbeat leaves the module out. While a callback does not end, the gateway refuses every new session and takes nothing more from the server. **A revoked access does not reach the running sessions of this gateway until the callback ends or the gateway is restarted: they stay open. The same is true for a session that somebody ends by hand.** After 6 seconds `werbot_gateway_module_updates_stuck` is 1, `/readyz` has a second line, and the log names the module (`gateway: module snapshot callback does not end, new sessions are refused`). Then restart the gateway at once. The old process may not end by itself: its sessions drain and their ends are sent, then it waits for the callback until the service manager kills it. One that you started by hand you have to kill after the drain.

**Rules that change while a session starts.** Modules read their rules from the parts, and the gateway asks them about a session while it opens it. When the parts change after that and before the server has started the session, the session is refused with `Gateway is not ready, try again later`; the next try opens on the new rules. The server knows such a session already, so it is in the list with the end reason `error`, and the gateway logs `session: refused, the module rules changed while it opened`. The parts change with a rule of a module, and with members, teams, resources or labels that a rule covers; the part of password rotation has no rules and does not count. No other policy change refuses a session this way. A stream or web application session of an agent ends with `access_revoked` instead ([Output filters](#output-filters)).

**Required modules.** On every session start the server asks the modules' session requirements (only those whose feature is enforced). A session that requires a module opens only on an instance whose last heartbeat lists it, and the gateway checks again that the module is available there. Otherwise the user gets `Gateway pool is missing a required module, contact your administrator`: a refusal before the start is reported as `module_unavailable` ([Channel checks](#channel-checks)), a session refused after its start ends with `module_unavailable`. A requirement that fails refuses the session. A gateway of a release without module requirements reports no modules, so sessions that require one are refused on it.

**Admin slot.** The `admin` credential of a resource ([connectors.md](connectors.md#admin-slot)) never goes to a session. The server sends it with a session start only when a requirement for this user asked for it and its module runs on the instance. A module on the gateway reads `admin`, or `primary` outside the [read-only check](databases.md#agent-credential), through `GetProbeCredential` only when a module the instance runs asked for the admin credential: the resource must be in the instance's pool and the snapshot's version current; otherwise `admin` is not found and `primary` is refused as for the read-only check. These reads are not audited. Their version is the later of the credential's and the resource's `updated_at`, so a resource edit makes a module's pending credential change fail.

**Module calls.** A gateway module calls its server half through the tunnel (`ModuleCall`, at most 1 MiB). The server answers `Unimplemented` (`unknown module call <method>`) for a method no module registered and `PermissionDenied` while the module is not enforced. A `*connect.Error` of the handler reaches the gateway as it is; any other error or a panic of the handler is `Internal` `module call failed`. The server counts calls in `werbot_tunnel_module_calls_total{method,code}` (`method` is `unknown` for an unregistered one, `code` is `ok` or the Connect code). A report (a call without an answer) goes to the spool first (`spool/reports/`), is delivered in order and retried across restarts. A report the server refuses, or one that fails 10 times in a row while the server is reachable (tries during a recording upload do not count), moves to `spool/rejected/reports/` (`werbot_gateway_reports_rejected_total{method}`).

**Credential issuers.** A module can give a session its own credential in place of the resource's, for example a database user made for that session. The gateway asks the issuers of the resource type after the server started the session: each `Issue` has 10 s. A failed issuer refuses the session with `dynamic credential failed`, and the session ends with `error`; the log gets the issuer's error text. The gateway releases each issued credential once when the session ends, last first, all within 15 s. Metrics: `werbot_gateway_credential_issue_seconds{feature}` and `werbot_gateway_credential_errors_total{feature,op}` (`op` is `issue` or `release`).

**Dialing targets.** Modules reach targets through the session dialer, so the [embedded gateway](#embedded-gateway) restrictions apply to them too. An SSH login of a module never trusts a host key on first use: the host key must match the key pinned by an earlier session, or a host certificate where the resource requires one. On a host no session has ever reached, the module fails with `host key not pinned`; open one session to the resource first.

**Session gates.** A module can hold a session until it lets it through and drive it while it runs (`SessionGate`, used by moderated sessions); see [Session gates](#session-gates).

**Output filters.** A module can filter what a session shows before the client, the recording and its watchers see it (`OutputFilter`, used by PII masking); see [Output filters](#output-filters).

**Columns modules read.** Modules read these core columns directly and the core keeps them: `resource(id, org_id, name, type, gateway_id)`, `resource_label(resource_id, org_id, key, value)`, `session(id, org_id, resource_id, gateway_id, gateway_instance_id, user_id, kind, started_at, ended_at)`, `users(id, login)`, `credential(id, org_id, resource_id, slot, ref)`, `secret_store(org_id, name, kind)`, `organization(id, state)` and `gateway_instance(org_id, version, last_seen_at)`.

## Session gates

A gate is asked about every session while its feature is enforced, after the policy allowed the session. The gate sees the session without its credential.

- **Restrictions.** A session a gate governs may not do what a moderator cannot see. A file transfer (`scp`, `sftp-server` or `rsync` as an exec or a terminal command, and the `sftp` subsystem) gets `file transfer is not allowed in this session`. A port forward, a remote forward (`ssh -R`), a datagram and a stream the resource type records as a terminal get `port forwarding is not allowed in this session`. A PostgreSQL `COPY` gets `werbot: COPY is not allowed in this session` (SQLSTATE `42501`); the session goes on ([databases.md](databases.md#moderated-sessions)). These refusals come before the session starts and are reported as `restricted`.
- **First decision.** The server starts the session, then each gate that applies must start it or have it wait within 20 seconds; the gateway issues the session's credential only after that. A gate that refuses, fails, panics, returns before it started the session or does not decide in time refuses the session. The user gets the gate's text, or `session gate failed` or `session gate timed out`, and the session ends with `gate_denied`.
- **Waiting.** Only a terminal and a PostgreSQL client can wait. A terminal prints each wait text on its own line; PostgreSQL clients get it as a `NOTICE` after their login is accepted. Any other session a gate would have wait is refused with the gate's text. A session reaches its target only when every gate that applies started it: nothing the client sends before is lost, and nothing reaches the target.
- **Pause.** A gate can pause a running session: the client's input and the target's output wait at the gateway until every gate that paused it resumed it. A terminal prints `Session paused: <reason>` and `Session resumed`. The tail of an exec's output that the credential mask holds also reaches the client only after the pause ends. While a session waits or is paused, its idle timeout does not run; its maximum duration does.
- **End.** A gate that ends a running session closes it with `Session closed: <reason>` and the end reason `terminated`. A gate that fails or panics after the start ends it with `Session closed: session gate failed` and `error`.
- **Moderators.** A moderator of a gated session (web UI, [web-terminal.md](web-terminal.md#moderation)) sees a terminal's window and output, or the query log lines of a database session, and the moderation events: `state`, `joined`, `left`, `waiting`, `started`, `paused`, `resumed`. Joins, leaves and the moderator's `pause`, `resume` and `terminate` go to the gates, which decide. Nobody moderates their own session; a session takes at most 16 moderators. A slow moderator loses events; the session never waits for it.
- **Metrics.** `werbot_gateway_gate_waiting` is the number of sessions waiting for their gates. `werbot_gateway_gate_denied_total{reason}` counts the sessions that gates and their restrictions refused: `restricted`, `denied` (the gate's refusal), `timeout` and `error`.

## Output filters

A module's output filter (`GatewayHost.AddOutputFilter`, Enterprise PII masking) is asked about every session while its feature is enforced, after the policy and the [session gates](#session-gates) allowed the session and before the server starts it. It sees the session as a gate does, without its credential, and answers within 10 s with the session's filter or none. With no filter added nothing is asked and no session changes. A session keeps the filter it started with; an agent's stream session (a run's warm `db_query`, `http_request` or `mcp` session) and its session on a [web application](apps.md#ci-and-agents) end with `access_revoked` as soon as a snapshot arrives whose module parts changed (a rule added, edited or removed; the part of password rotation does not count), so the run's next call or request opens a new session that is asked again ([agents.md](agents.md)).

- **Restrictions.** A filtered session gets the restrictions of a gated one ([Session gates](#session-gates)), reported as `restricted`. In a cluster they refuse the forms of `kubectl cp` and `kubectl port-forward`, with texts of their own ([copies](kubernetes-sessions.md#copies)).
- **Refusals.** A session other than a terminal or exec whose connector cannot filter it (`redis`, for one) is refused with `PII masking is not supported for <type> <kind> sessions` and reported as `pii_unsupported`. A filter that fails, panics or does not answer in time refuses the session with `PII filter failed` (`pii_filter_failed`); a client that leaves meanwhile is no filter failure. Refusals of the policy and of the gates come first, with their own texts.
- **Terminals and commands.** Terminal, console and exec output passes the filter before the client, the recording, live view observers and moderators, also during a pause; input and console markers are recorded as typed. Exec output is first masked of the session credential where the organization masks it, so the filter never gets the credential and the recording holds `[masked]` in its place. A filter may hold an unfinished line for a moment; its tail reaches the client and the recording before the session ends.
- **Database replies.** The connectors pass the values of replies through the filter, after the agent masking, as the table below shows. The query log of a database session, and so its moderators, gets each line through the filter as a JSON document.
- **Failure.** An error or a panic of the filter, or a reply the connector cannot pass through it, ends the session with `pii_filter_failed`: nothing after it reaches the client or the recording, a terminal reads `PII filter failed`, a web terminal closes with `error`. Other sessions go on. `werbot_gateway_filter_failures_total` counts these sessions.

| Type | Under a filter |
| --- | --- |
| `postgres` | Every `DataRow` value and the texts of errors, notices and notifications (with `Where` and the internal query). Text values come back as text; `json` and `jsonb` pass as documents (a binary `jsonb` of another version than 1 becomes NULL), and one that the agent masking turned into invalid JSON ends the session. A changed `bytea` in text format (`\x` hex) comes back changed as hex; a changed value of any other type (numbers, dates, arrays, binary `bytea`) becomes NULL, as do a binary value of a type the gateway does not know and a changed value of an undescribed column. A row over 64 MiB ends the session. |
| `mysql` | Every column of text and binary protocol rows and the database's error texts (masked, then filtered). A changed value of a non-text type (numbers, `DECIMAL`, dates and times, `BIT`, `GEOMETRY`) becomes NULL, also in a `NOT NULL` column; binary strings (`VARBINARY`, `BLOB`) come back changed, as text does; `JSON` columns pass as documents. A row longer than one packet ends the reply with ERR 1317. The info text of an OK packet (server counters) is not filtered. A filtered session does not offer `CLIENT_SESSION_TRACK`; a client that sends it anyway may misread OK packets. |
| `mongodb` | Strings, JavaScript and symbols of reply documents, error documents included; a changed value of any other type becomes null. A reply the gateway cannot rebuild ends the session. Compressed replies stay refused, and documents nest at most 200 levels, as for every session. |
| `elasticsearch` | The response body, read whole: `application/json` and `*+json` as one document, NDJSON line by line, `text/*` and `application/yaml` as text, an empty body as it is. Any other type, or a compressed body, gets the gateway's 502 `werbot: response format <type> cannot be masked`. A body over 64 MiB ends the session. |
| `site` | The response body, read whole: JSON value by value, any other UTF-8 text as text (SVG too), an empty body as it is. Images and fonts pass unread, as they arrive and outside the 64 MiB below, when both the `Content-Type` and the start of the content say so: PNG, JPEG, GIF, WebP, BMP, ICO, WOFF, WOFF2, TTF, OTF, TTC and EOT. The filter does not look inside them, so a scan, a chart or the metadata of an image can show personal data. Everything else (other binary content such as AVIF, a font sent as `application/octet-stream`, a compressed or partial body, an event stream, a text that is not valid UTF-8 or declares another charset than UTF-8, US-ASCII, ISO-8859-x or windows-125x, an answer of a JSON type that cannot be read or repeats a name in an object, a text that begins like such JSON and has a `\u` escape) gets the gateway's 502 `werbot: response format <type> cannot be masked`. WebSocket and gRPC requests get 403 `werbot: output filter does not support websocket or grpc` before the application is called. JSON behind other text (`INFO {"a": …}`) is read as text, so a value in it that is written with `\u` escapes passes. Response headers are not filtered, so personal data in them is shown; trailers are dropped. The answers a session holds at one time share 64 MiB and count as their bytes arrive; one that does not fit, or has no end (a log tail, a JSON watch), gets 502 `werbot: response exceeds the output filter buffer`, and several large ones that arrive together can all get it. The session goes on after each of these. |
| `kubernetes` | JSON whole, a watch line by line, logs as text while they come, other text whole. Any other type gets the gateway's 502 as a Kubernetes status. The output of `exec` and `attach` passes like terminal and exec output; `cp` and `port-forward` are refused ([PII rules](kubernetes-sessions.md#pii-rules)). |
| `mcp` | Every message from the server except the answers to `initialize` and the `*/list` requests: a JSON body as one document, read whole; Server-Sent Events one at a time, on the long-lived `GET` stream too. Another content type is refused, nothing of it forwarded; a message or event over 64 MiB, or event data that is not JSON, ends the session. An event named other than `message` is dropped. |

Limits: input and its echo are never filtered, and what a filter does not recognise (encoded output, a value split across pauses) passes; the module's documentation lists what it masks. A NULL in place of a changed value can fail a client that expects a value, for example in a `NOT NULL` column. Upgrade the server before the gateways: an older server refuses a heartbeat that reports `pii_unsupported` or `pii_filter_failed`.

## SSH address

The SSH address of a pool is the `host:port` that users and the [werbot CLI](cli.md) connect to: the DNS name of the instances or of their load balancer, for example `gw.example.com:2222`. An owner or admin sets it on the Gateways page (pool details, SSH address) or with `GatewayService/UpdateGateway` (`{"id": "<pool id>", "sshAddress": "gw.example.com:2222"}`); an empty value resets it. The port must be 1 to 65535.

The pool details also show the pool host key, and the API returns it with the pool (`host_key`) and with each resource from `ListAccessibleResources`. `werbot ssh`, `werbot ssh-config` and `werbot connect` write it to the profile's `known_hosts`, so `ssh-keyscan` is no longer needed. When the server cannot read the host key of a pool, `ListGateways` returns the pool with an empty `host_key` and `ListAccessibleResources` fails for the whole organization: do not trust the key a gateway shows on first use instead ([When a key cannot be read](organization-data.md#when-a-key-cannot-be-read)). A pool needs no address while its [relay](#relay) is on. A pool with neither fails for its resources with `gateway address for <resource> is not set`.

## PROXY protocol

Set `WERBOT_GATEWAY_PROXY_PROTOCOL=true` only behind an L4 balancer that sends the header: HAProxy `send-proxy-v2`, nginx `proxy_protocol on`, AWS NLB with proxy protocol v2. Then every SSH connection must start with the header, and port `2222` must be open to the balancer only. Otherwise a client can forge its IP, and IP and country rules rely on it.

## WebSocket input

The WebSocket input carries SSH over one HTTPS port, so a gateway can sit behind an L7 load balancer that terminates TLS (nginx, Cloudflare, AWS ALB). Clients then need neither the SSH port nor a direct TCP path to the gateway. Set `WERBOT_GATEWAY_WS_ADDR` (for example `:8022`) to enable it; empty (default) opens no listener.

- Only `GET /v1/ssh` upgrades. Any other path answers 404, another method 405, a request without `Upgrade` 426, and a browser `Origin` of another host 403. SSH travels in binary messages; a text message closes the connection.
- Behind the input runs the same SSH server as on the SSH port: the same host key, public key and certificate login, keyboard-interactive MFA, the menu, `direct-tcpip`, `datagram@werbot.com`, policy and audit. Sessions record the transport `ws`.
- The SSH host key is checked inside SSH, so a balancer that terminates TLS cannot impersonate the gateway.
- TLS on the gateway itself: set `WERBOT_GATEWAY_WS_TLS_CERT` and `WERBOT_GATEWAY_WS_TLS_KEY` (PEM files, both or neither; TLS 1.2 or later). The files are read at start; an unreadable file stops the gateway. Without them the input speaks plain HTTP for a balancer that terminates TLS.
- Client IP: the PROXY protocol never applies to this input. `X-Forwarded-For` counts only when the TCP peer is inside `WERBOT_GATEWAY_TRUSTED_PROXIES`; the client is then the rightmost address that is not a trusted proxy. Any other peer is identified by its TCP address. That IP goes to sessions, audit, denials and IP rules.
- The gateway pings every connection every 30 s and closes a peer that does not answer within another 30 s. The pings keep the connection open through the idle timeouts of nginx (60 s), Cloudflare (100 s) and AWS ALB (60 s).
- A connection must authenticate within 30 s, as on the SSH port. On shutdown the input stops taking upgrades and its sessions drain like SSH ones.
- Health check of the balancer: `GET /readyz` on `WERBOT_GATEWAY_HTTP_ADDR`.

Tell clients the public URL of the input with the pool's `ws_url` (`ws://` or `wss://`, path `/v1/ssh` by default): `GatewayService/UpdateGateway` with `{"id": "<pool id>", "sshAddress": "gw.example.com:2222", "wsUrl": "wss://gw.example.com/v1/ssh"}`. The call replaces both addresses, so send both.

nginx in front of the input:

```nginx
location /v1/ssh {
  proxy_pass http://gateway:8022;
  proxy_http_version 1.1;
  proxy_set_header Upgrade $http_upgrade;
  proxy_set_header Connection "upgrade";
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_read_timeout 1h;
  proxy_send_timeout 1h;
}
```

Put the nginx address in `WERBOT_GATEWAY_TRUSTED_PROXIES`, for example `10.0.0.5/32`.

Cloudflare: use a proxied DNS record with WebSockets on, and an origin port from Cloudflare's list of HTTP(S) ports. Set `WERBOT_GATEWAY_TRUSTED_PROXIES` to the Cloudflare IP ranges, or to `127.0.0.1/32` when `cloudflared` runs on the gateway host.

## Connect

Users log in with their SSH key or with the short-lived certificate of `werbot login` ([cli.md](cli.md)):

- `ssh -p 2222 <login>+<resource>@<gateway>` runs a shell or a command on the resource.
- `ssh -p 2222 <login>@<gateway>` shows a menu of the resources the user may open (interactive terminal only).
- `ssh -p 2222 -L <port>:<host>:<port> <login>+<resource>@<gateway>` forwards a port. For an `ssh` resource this needs `port_forwarding` (default `false`); a host equal to the resource name (case-insensitive, as `werbot connect` sends it) is `localhost` on the target, so `<resource>:<port>` reaches that port of the target itself.
- UDP and port access without `-L`: [connect.md](connect.md).

A connection must authenticate within 30 s. The server lookup of each offered key counts toward it, so a slow control plane may cut a client that offers many keys.

Two SSH extensions serve `werbot connect` on the same port, only for a `<login>+<resource>` login:

- The channel `datagram@werbot.com` opens one datagram session. Its open data is as for `direct-tcpip`. Each datagram is one frame `flow uint32 | len uint16 | payload`, big-endian, up to 65535 bytes; one channel carries many client flows.
- The global request `resource@werbot.com` answers the resource type, session kinds and ports as JSON after the same access check with port 0, for example `{"type":"tcp","kinds":["stream"],"ports":[{"port":5432,"end_port":0}]}`.

The payload `local-token` of that request says that the client's local port for the resource asks for a token; a stream to a `kubernetes` resource opens only on a connection that said it for that resource.

A refused, unknown or menu-login request gets `false` without payload, so it reveals nothing about resources the user cannot open; a refused one is audited as `session.deny`. A gateway that is not ready answers `false` with the text `Gateway is not ready, try again later`.

## Resource types

**Telnet.** A `telnet` resource opens as a terminal (`ssh -t -p 2222 <login>+<resource>@<gateway>`; TERM and window changes go to the target as NAWS; commands are not supported) or as a stream for a local telnet client (`ssh -p 2222 -L 2323:<host>:23 <login>+<resource>@<gateway>`, then `telnet 127.0.0.1 2323`). In the stream case the gateway is the telnet server to that client: it waits up to 1 s for its TERM and window, and only then dials the target. When the resource has a `login` and a password credential, the gateway logs in at the target's `login:`/`password:` prompts within 10 s and shows the output after the password prompt with the password removed; the login lines are not recorded. A refused or timed-out login ends the session with `Login to <resource> failed`. Without a login or a password the user answers the target's prompts. The gateway-to-target leg is plain text, as telnet is: run the gateway next to the equipment, in an isolated segment.

**TCP.** A `tcp` resource opens as a stream (`ssh -p 2222 -L 5432:<host>:5432 <login>+<resource>@<gateway>`). The gateway dials the resource host at the requested port, which must be inside the resource port ranges, and relays the bytes both ways. A close of one side reaches the other as a half-close, so a request/response protocol sees the end of its input. The session ends when both sides have closed. Nothing is recorded, only bytes are counted. A failed dial ends the session; the error does not name the target.

**UDP.** A `udp` resource is reached only through `werbot connect`. The gateway opens one target socket per client flow on its first datagram. Limits: 32 flows per session (datagrams of the 33rd flow are dropped, the session continues) and 8192 bytes per datagram (a larger one, either way, is dropped). A session with 32 flows holds about 512 KiB of memory (an 8 KiB buffer and a reader goroutine per flow). A flow without traffic for the resource's `flow_idle` (default `2m`) closes and reopens on its next datagram. An ICMP port-unreachable from the target is ignored. Drops count in `werbot_gateway_datagrams_dropped_total{reason="flows"|"size"}`.

**Site.** A `site` resource is a web application behind the `https` front of the gateway (`WERBOT_GATEWAY_HTTPS_ADDR`, the apps domain and certificate of the pool): see [apps.md](apps.md). The gateway decides each of its requests as `site.query` ([apps-presets.md](apps-presets.md#request-classes)).

**Kubernetes.** A `kubernetes` resource is the API of a cluster behind the `https` front of the gateway: see [kubernetes.md](kubernetes.md). The gateway also [checks](kubernetes.md#resource-check) what its account may do there. Mode `in_cluster` needs a gateway that runs in that cluster with its own service account; the [embedded gateway](#embedded-gateway) refuses it.

## Channel checks

A suspended or blocked organization, or one that waits for its deletion, gives its gateways an empty policy: open sessions end and no new one starts ([failure-modes.md](failure-modes.md#an-organization-that-is-not-active)). The [purge](organization-data.md#delete-the-organization) deletes the pools, instances and join tokens of the organization. Stop those gateways; an [embedded gateway](#embedded-gateway) changes to another organization by itself.

Every channel is checked when it opens:

- A stream or datagram target must be `host:port` with a port above 0.
- An `ssh` resource without `port_forwarding` refuses every target.
- Unless the resource allows any target (`ssh` with `port_forwarding`), the host must be the resource's host or its name and the port one of its ports; otherwise the user gets `Access denied`.

Each session counts bytes and datagrams both ways (`up` is client to target). Every fourth heartbeat (60 s) reports the counters that changed, and the session end carries the final ones (`werbot_gateway_session_bytes_total{direction}`, `werbot_gateway_datagrams_total{direction}`).

Every 5 s the gateway ends sessions without traffic for their idle timeout (`idle_timeout`) or older than their maximum duration (`max_duration`); a terminal first prints `Session closed: idle timeout` or `Session closed: max duration reached`. On each new policy snapshot and every 60 s it re-evaluates every running session against bindings, resources and their targets, the preset of a `site` and the role its headers carry, network, country and schedule rules, the IP blocklist, and organization and team membership. It ends refused sessions with `access_revoked` and applies changed resource timeouts. A session of [support](support-access.md) also ends when the time of the access is over, with `support_access` and, in a terminal, `Session closed: support access ended`. The gateway knows that time and needs no server for it. A revoke, or another early end, reaches it only through the tunnel.

An SSH client may still hold a session that has ended: a suspended `ssh` process, `ssh host cmd | less` waiting in the pager, a local program behind `ssh -L` or `ssh -R` that reads nothing, a slow link. The end does not wait for it. The output of the session is cut 8 s after the end, also for a client that still reads: the gateway closes the channel of the session (a remote forward has none of its own). The session is over at 10 s, whatever the reason of the end: its recording is closed, its end is recorded and its slot in the session limit is free. A command that finished by itself has not ended while its client still takes output: a reader in a pager gets all of it and the exit status.

The connection and its other sessions stay. A user who reads on in the pager gets the output that was already on its way (up to about 2 MiB), then `ssh` exits with 255. The gateway closes the whole SSH connection, and logs a line at `WARN` with the reason, only when:

- its last session is over, the client still holds one that has ended, and the wait for the client is over too. How long the gateway waits depends on why the sessions ended:
  - not at all when the last session itself lost its access (`access_revoked`, `terminated`, `policy_stale`, `support_access`, `gateway_removed`) or its input (`input_overflow`, which counts as lost access below too) and the client holds it. A client whose input was lost so has 10 s after the end for the output still waiting for it;
  - 10 s when an earlier session lost its access and the last one ended otherwise, so that the output and the exit status of the last one get out. Once the client has let go of the session without access, the next cases apply;
  - 5 minutes when no session the client holds lost its access: they ended, for example, with `idle_timeout` or `max_duration`. `ssh host cmd | less` can still be read in that time. When the policy meanwhile no longer allows a session the client holds, or the support access it ran under ends, the connection closes within 5 s. A rule for commands ends the wait of a command over 4 KiB only once that command finds a turn ([policies.md](policies.md)), at the latest after a minute without one. Terminating a session that has already ended changes nothing: the wait goes on, but no new output gets out;
  - when all output fit on its way and only the client's answer to the end is missing, the idle limit of the connection (`WERBOT_GATEWAY_IDLE_TIMEOUT`) applies. The connection closes 10 s after the end of a session that lost its access, and within 5 s when the access goes later;

  a session that opens on the connection, or the client taking the output, ends the wait, and the connection stays. A refused session does not end it. A session that waits for an approval or a second factor is not cut: when the wait is over meanwhile, the connection closes only if that session is refused. One that waits in a [session gate](#session-gates) has opened already. Output the client has not read when the connection closes is lost;
- the client holds too many of them: 16 waiting calls on one connection or 64 of one person on all connections to the instance. A session leaves two or three;
- more than 64 channels of the connection wait longer than 30 s for the client's answer to their end, for example after a target with many forwarded connections restarted. The answer comes behind the output that is on its way, so a client loses the connection too when its link is so slow that this takes longer than 30 s, or when its local programs do not read;
- the unread input of all connections is over the memory limit of the gateway, channels whose end no client has answered hold more than a quarter of that limit, and its user holds the most of them ([scaling.md](scaling.md#resources)). A session that still runs on it ends with `input_overflow`;
- it runs no session, and its user holds the most unread input while all connections together are over the memory limit of the gateway ([scaling.md](scaling.md#resources));
- it lost a channel because of that memory limit, and the output that waits before the end of this channel does not get out: its client takes less than 160 KiB in 10 s, or not all of it in 4 minutes. Over 1.25 times the limit 5 s without any progress are enough, and over 1.5 times the limit one second even when the client reads. This ends the sessions that still run on it too ([scaling.md](scaling.md#resources));
- a remote forward (`ssh -R`) ends that the client did not cancel.

A command of a cluster (`kubectl exec` or `attach`) is a session of its own inside the session of its connection. It takes a slot of the session limit and has its own [idle limit](kubernetes-sessions.md#commands). The same holds for it over [`werbot connect`](kubernetes.md#werbot-connect). When the command ends, for example because an administrator terminates only it, and its output still waits for the client 10 s later, the session it ran in ends too, because both share one channel; the other sessions of the SSH connection go on as above. If the output of a `kubectl cp` out of a pod waits for such a client, the copy ends at once, but the session it ran in stays open until the client reads on, somebody terminates that session or the connection ends. On the `https` front the gateway closes the connection of the command within a few seconds of its end, whatever the client does, and the other requests of the session go on.

Refused connections (`denied`, `restricted` for a channel a [session gate](#session-gates) restricts, `target_not_allowed`, `unsupported_type`, `unsupported_kind`, `local_token_required` for a stream to a cluster that does not come from a port with a token ([kubernetes.md](kubernetes.md#werbot-connect)), `busy`, `spool_full`, `approval_denied` and `approval_timeout` for a command whose approval was refused or not decided in time, `module_unavailable` for a session whose required module the instance does not run ([Enterprise modules](#enterprise-modules)), `pii_unsupported` and `pii_filter_failed` for a session an [output filter](#output-filters) cannot mask or that failed before the start, and `auth_failed` once per SSH connection that offered only refused keys) go to the server with the next heartbeat and become `session.deny` audit events; the target of a refused command is the command, for a cluster `<namespace>/<pod>/<container>` and then the command (the first 1024 bytes). A refused console line becomes `session.command_denied` on its session ([policies.md](policies.md#command-console)). `not_ready` is not reported, nor is a command past the [limit of approval requests](mfa.md#rate-limits). Per-heartbeat limits: [security.md](security.md#threat-model).

## Lock mode and clock

The gateway checks every open session again when a new snapshot arrives and when a grant or lock of the snapshot expires ([jit.md](jit.md#ending-sessions)).

- **Clock.** Expiry is measured by the clock of the gateway host, not of the server. Run NTP (chrony, systemd-timesyncd) on every gateway host: a clock that runs behind keeps sessions open past their grant, one that runs ahead ends them early.
- **Without the server.** Expiry needs no server: the timer works from the last snapshot. Revokes and new locks reach the gateway only through the tunnel.
- **Lock mode** is an organization setting (Settings, General, `lock_mode`). With `best_effort` (default) open sessions keep running while the tunnel is down. With `strict` the gateway ends every session with `policy_stale` (log line `policy is stale, sessions terminated`) once the tunnel has been down for more than 60 seconds (checked every 5 seconds, so 60 to 65 seconds after it notices the loss: at once when the connection closes, within 25 seconds when the line goes silent); a reconnect resets the wait. Use `strict` when a lock must win over availability. While the [installation waits for its confirmation](failure-modes.md#gateways-and-sessions-while-the-installation-waits), sessions end like this with both modes.

## Recordings

Recorded: `ssh` terminal and exec sessions, `telnet` terminal and stream sessions, and each `kubectl exec` or `attach` of a cluster ([commands](kubernetes-sessions.md#commands)). Streams of `ssh` (`ssh -L`), `tcp` and `udp` are not recorded; they count bytes and datagrams only.

- Recordings are asciicast v2 in gzip chunks of up to 64 KiB raw, flushed at least every 10 s.
- Chunks and session ends go to the spool (`WERBOT_GATEWAY_DATA_DIR/spool`) first and upload through the tunnel: the chunks and the session end, then the closing manifest.
- While the server or its recording storage is unreachable, running sessions continue and the spool keeps their data. A session whose unsent data reaches 64 MiB in that time ends with `recording_unavailable`.
- While the server takes the recordings, but slower than a session writes, the session [waits for it](#long-transfers) and does not end.
- On shutdown the gateway writes the rest of the recordings to the spool and delivers the session ends, [within 20 s](#readiness-shutdown-and-limits). What is on the disk but not delivered goes after the next start.
- Data the server refuses moves to `spool/rejected/`, which no longer counts toward `WERBOT_GATEWAY_SPOOL_MAX`. The gateway logs `spool: session refused, moved to rejected` with `session_id` and `path`. The files stay on its host: it does not send them again, and there is no supported way to bring them in. A running session whose recording the server refuses ends with `recording_unavailable`. This happens to the old spool of an instance that enrolled again with a new identity; those recordings stay unverified. It also happens to what a gateway had not sent when it was [removed](#what-a-removal-does) while it was offline: it stays in the spool of its host, and the server does not take it any more, not after a new enrollment either.
- Metrics: `werbot_gateway_spool_bytes` (unsent bytes) and `werbot_gateway_sessions_rejected_total{reason="spool_full"}`.

### Long transfers

A transfer through a command (`ssh <host> 'cat > file'`, `ssh <host> 'cat file'`, `scp -O`, `rsync`) is an `exec` session, so the recording holds all of its data. It is no faster than the upload of its recording: near 64 MiB not yet sent, the session waits until the server has taken more. When many transfers run at once, they share the room that is left under `WERBOT_GATEWAY_SPOOL_MAX` and wait earlier, so that new sessions still get in. Uploads that wait also hold unread input: with a container of 1 GiB more than about 70 at once reach [that limit](scaling.md#resources), and some of them end with `input_overflow`. Only the transfer itself waits, for its input or its output; other sessions, a kill and a withdrawn access do not.

All transfers of a gateway share one upload. In our runs with random data, which does not compress, it took about 10 to 12 MB/s in all, and about 5 MB/s with 5 ms of delay between the gateway and the server. One transfer of 2 GB took 198 s, or 378 s with the delay; five of 2 GB at once took 994 s. All of them arrived whole.

A database session waits in the same way when its query log grows faster than it can be uploaded. While its log buffer is full, a cancelled query (Ctrl-C) reaches the database only once there is room again; a kill of the session works at once. A session that ends by itself can keep its place for some seconds longer, until the rest of its log is written.

The wait has a limit. When the server has not answered for 15 seconds, or it has not taken the recording of this session for 15 seconds because its storage fails, the transfer goes on without a wait. At 64 MiB not yet sent the session then ends with `recording_unavailable`, which its page shows as **End reason**. In our runs fast transfers came through 8 and 12 s without a server and stood still for up to 10 s; an outage of 60 s ended them. The same outage also ended transfers of 1 MB/s, about 8 s after the server was back: their upload had not begun again yet. The transfer stops early and the client does not name the cause:

| Client | Exit code | Prints | Leaves |
| --- | --- | --- | --- |
| `ssh` with `cat`, both ways | 255 | nothing | an incomplete file |
| `scp -O` | 1 | `lost connection` | an incomplete file |
| `rsync` | 255 | `rsync error: unexplained error (code 255)` | no file under the target name |

Check the exit code and compare the size or a checksum of the file.

`sftp` and `scp` do not wait for a recording, so they suit large files better. OpenSSH 9.0 and later transfer over SFTP by default, `scp -O` does not. The user needs the action `ssh.sftp` on the resource, and the target must serve SFTP ([sftp.md](sftp.md)). The content is then not recorded: the query log keeps the operation, the path, the bytes and the SHA-256. 1 GiB of text and of random data arrived whole with `scp` in our runs.

## Readiness, shutdown and limits

- `WERBOT_GATEWAY_HTTP_ADDR` enables `/readyz` and `/metrics`. `/readyz` answers 200 while the tunnel is up with a policy snapshot, a session slot is free and no drain runs. The first line of the body is then `ok`. A second line, `module updates stuck, new sessions are refused`, means that an Enterprise module does not finish its work on the last snapshot. The status stays 200, so a balancer or Kubernetes does nothing about it. Restart the gateway at once ([the old process may need a kill](#enterprise-modules)): until the module finishes or the gateway is restarted, a revoked access and a session ended by hand do not reach its running sessions ([Enterprise modules](#enterprise-modules)).
- The compose files have no Docker healthcheck for gateways: the distroless image has no curl, and `werbot-server healthcheck` checks only a server. Balancers and Kubernetes read `/readyz`.
- On SIGTERM the gateway stops accepting connections, and running sessions continue for `WERBOT_GATEWAY_DRAIN_TIMEOUT` (default `30s`); the rest end with `gateway_shutdown`. Then the gateway has up to 20 s to write the rest of their recordings to its disk and to deliver the session ends, so a stop takes up to 50 s with the default. It gives up earlier when nothing gets to the disk for 10 s, and once all is written it waits at most 10 s for the delivery. What it could not write is [missing in the recording](failure-modes.md#end-reasons). Within the same total, a client that does not take its exit status can hold the drain for up to 10 s, also when no session was cancelled. The package unit, the chart and the compose files of a standalone gateway wait 60 s.
- Above `WERBOT_GATEWAY_MAX_SESSIONS` (default 10000) new sessions get `Gateway is busy, try again later`. The same answer comes while the unsent spool is at `WERBOT_GATEWAY_SPOOL_MAX` (default `1GiB`); that cap affects recorded sessions, and every SSH terminal or exec session is recorded. A session with a command over 4 KiB also gets it when the policies change while it starts and the command finds no turn to be checked again ([policies.md](policies.md)). Details: [configuration.md](configuration.md#readiness-drain-and-limits).
  - A full spool refuses the new recorded sessions of all users until enough of it is uploaded; open sessions go on. Many large transfers through commands leave little room under the cap. Measured with the default cap: 24 transfers of 200 MB at once held about 984 MiB of it and all arrived whole. With 16 of 300 MB the servers then went away for 5 minutes: all 16 ended with `recording_unavailable`, the spool stayed at the cap for the whole outage, and it was empty about 2 minutes after the servers were back. Until there is room again, new recorded sessions can be refused.
  - The cap stops new sessions only. Running ones go on writing. While the server answers, they wait for it and the spool grows past the cap by about 1 MiB for each recorded session at most. While it does not, each can have up to 64 MiB not yet sent. The volume of `WERBOT_GATEWAY_DATA_DIR` needs room for the cap and 64 MiB more for each recorded session that moves much data at the same time. For many large transfers through commands at once, raise the cap and the volume together.
- One user can have at most `WERBOT_GATEWAY_MAX_SESSIONS_PER_USER` sessions (default 500, `0` turns the limit off) on one gateway at the same time; other gateways of the pool count for themselves. Sessions of every kind count, also those of service accounts; the sessions of an agent count for its sponsor. A session counts from its start, also while it waits for a second factor or an approval, until its recording is on the disk. One more session gets `You have too many open sessions on this gateway, close some and try again` before the server or an approver is asked: in the terminal, as HTTP 403 on a web application or a cluster, and for a forwarded port in the window of `ssh` or `werbot connect` ([databases](databases.md#too-many-connections)). The sessions that are open go on, and other users notice nothing.
  - Each connection of a database client is a session, so a connection pool or a [MongoDB client](mongodb.md) takes many. If a service account of an application needs more than 500 at once, raise the limit or add gateways to the pool.
  - A refusal is no audit event. The gateway logs `session: refused, the user has too many open` with the user, at most once a minute for each, and counts every refusal in `werbot_gateway_sessions_rejected_total{reason="user_limit"}`.
- A gateway bounds the SSH connections whose sign-in, second factor included, is not finished, as `MaxStartups` of OpenSSH does: past 256 of them a new connection is closed with a chance that grows to 1 at 1024. The limit counts all inputs and addresses together, signed-in connections do not count, and a refused client can connect again; `werbot_gateway_ssh_logins_refused_total` counts the refusals.
- Set `ulimit -n` to at least 4 × `WERBOT_GATEWAY_MAX_SESSIONS`; compose sets `nofile` to 65536.

## Embedded gateway

`werbot-server server --with-gateway` joins the system pool `local` of the oldest active organization with a system join token (max uses 1) per replica, so it needs no token from you. It waits for Setup, checking for an active organization every 5 s. It stays with that organization while it is suspended, blocked or waits for its deletion, and lets nobody in for that time. When the organization is purged, it forgets its identity within a minute and joins the oldest active organization again. An unreachable database or server does not make it forget. An instance that you delete on the Gateways page ends its sessions, is out and does not join again before its certificate expires, 8 to 24 hours later ([certificates](#certificates)); to keep it out for good, start the server without `--with-gateway`. To let it join earlier, delete `gateway.json` in its data directory (`gateway` under `WERBOT_DATA_DIR`, or `WERBOT_GATEWAY_DATA_DIR`) and restart the server. An instance enrolled by a version before 1.3.0 has not stored its organization, so after a purge it also waits for that expiry; the server logs one warning that names the file. Its SSH port is bound when the server starts, before `/readyz` answers 200; connections wait until the instance is enrolled. Before the instance is enrolled, database and enrollment errors are logged and retried: the wait doubles up to 5 minutes, with a new system token each time. A busy SSH port or a failure after enrollment stops the server. On shutdown the gateway drains its sessions before the server closes the tunnel, so allow `WERBOT_GATEWAY_DRAIN_TIMEOUT` plus about 60 s for the stop (compose: [install.md](install.md#docker-compose)). Its target restrictions: [configuration.md](configuration.md#embedded-gateway).

## Relay

With the SSH relay on, clients reach the SSH input of a pool through the server. The gateway needs no inbound port, and the pool needs no SSH address. `werbot ssh`, `connect`, `proxy` and agent runs try it after the SSH address and the WebSocket URL ([connect.md](connect.md#relay)).

- **Switch.** Owners and admins turn it on or off in the pool details (**SSH relay**) or with `GatewayService/UpdateGateway` and `{"id": "<pool id>", "sshAddress": "<address>", "wsUrl": "<url>", "relay": false}`. The call replaces both addresses, so send the current ones too; leave `relay` out to keep the switch. New pools have it on. Pools that existed before 1.3 stay off until you turn it on. Turning it off refuses new connections with the same `404` as for any pool a caller cannot reach; open ones go on. The pool shows its **Relay URL**, `WERBOT_WEB_URL` with `wss://` for `https://` (`ws://` for `http://`) and `/v1/ssh/<pool id>` added at the end (`relay_url`, empty while the relay is off).
- **Who.** Only a client signed in with `werbot login` or an agent run: the request needs its Bearer token. A request without a token, or with a cookie, gets `401`. The SSH session runs between the client and the gateway, which checks the certificate, the second factor and the policy as for a direct connection ([security.md](security.md#ssh-relay)).
- **Firewall.** A firewall in front of the gateway no longer limits who reaches the pool: every member of the organization who is signed in and passes the server's front end can open a connection, and the gateway then decides. Rules by IP, country or network and the audit see the client address the server saw. Behind a proxy set `WERBOT_TRUSTED_PROXIES`, or every client has the address of the proxy and those rules judge the proxy.
- **Version.** Clients need `werbot` 1.3 or newer: an older one knows no relay and fails on a pool without an address with `gateway address for <resource> is not set`. An instance serves the relay when it reports the capability `ssh-relay` (gateway 1.3 or newer). A pool with no such instance online answers `404`; in a mixed pool the new instances serve it.
- **Limits.** Per client address, 120 opens a minute for each signed-in user and 30 for requests without a token (they get `401`). Past it the answer is `429` with `Retry-After: 60`. A replica holds 1000 streams, shared with web terminals, and at most 250 of them for one person; agents use the limit of their sponsor. A gateway that stops answering frees its slot after about 30 s, a client within a minute. Every connection takes one more hop. For many short `ssh` calls from one address (Ansible, CI behind one NAT) share connections with `ControlMaster` ([cli.md](cli.md#openssh-config)), or give the pool an `ssh_address` or `ws_url`, which are tried first.
- **Plan limit.** Where the organization's plan limits relayed connections (`relay_connections`), a new one past the limit gets `429`. Open ones go on. How they are counted: [usage.md](usage.md#relayed-connections).
- **Programs that do not read.** When a program does not take its input, the SSH client waits and the output goes on; the connection stays open. When the client ends, its slot is free on the server within a few seconds.
- **Server restarts.** Relayed SSH connections end when their server replica stops. Give the pool an SSH address if its sessions must outlive a server restart.
- **Stop time.** A server replica can need up to 33 s to stop, so Docker's default of 10 s is too short for a container. The compose files set a longer time ([install.md](install.md#docker-compose)).

## Versions

A server accepts gateways of its own minor release and the two before it: server 1.3 accepts 1.1, 1.2 and 1.3. A gateway newer than the server is not supported. Each instance has a status on the Gateways page and as `GatewayInstance.version_status`:

| Status | Meaning |
| --- | --- |
| `ok` | Accepted. |
| `deprecated` | Accepted now. The next minor release of the server refuses it: update it. |
| `unsupported` | Refused: below the minimum, or a version that cannot be read (a `dev` build against a release server). |

- **Refusal.** `Enroll` and `Connect` answer `gateway version 1.0 unsupported, minimum 1.1`. The text shows the version as `major.minor`, so a refused 1.4.2 reads `1.4` next to a minimum of `1.4.3`. A refused enrollment spends no token use. A refused gateway retries after 1 s at first, later about every 30 s. Its recordings and session ends still arrive, because those calls check the certificate and not the version; the server may already have marked the session `gateway_lost`, and that reason stays until the gateway connects again. A gateway that is already connected is not cut: its sessions go on, and it is refused when it connects again. The page shows the last version the server accepted from a gateway, which a refused gateway may no longer run.
- **Letter.** Owners get one email at most every 7 days for the instances seen in the last 7 days that are not `ok`. It names the ones refused now and the ones refused after the next minor release.
- **Minimum.** The default minimum is `major.(minor-2).0` of the server. To change it, set `installation.gateway_min_version` (`x.y.z`; empty is the default) with SQL as the database superuser, or as `werbot_system` after `SET ROLE werbot_system;` (the login of `WERBOT_DATABASE_URL` is refused with `permission denied for table installation`); no API writes it. With the compose files: `docker compose exec -T postgres psql -U werbot -d werbot -c "UPDATE installation SET gateway_min_version = '1.0.0'"`. A value that is not `x.y.z` is rejected by the database, and a part above 2147483647 makes the server ignore the whole setting and use the default minimum. An enrollment sees it at once, a connected gateway at its next connect (up to about 36 minutes). A minimum above the server's own version also refuses its embedded gateway.
- **Development builds.** A server without a release version and without a minimum accepts every gateway. A release server refuses a `dev` gateway. With a minimum set, a development server refuses every `dev` gateway, its embedded one included.

Upgrade the servers first, then the gateways one instance at a time, each to the version of the servers: [upgrading.md](upgrading.md#upgrade-a-cluster). Gateways older than two minors go first, to the version the servers run now: [upgrading.md](upgrading.md#12--13-ssh-relay-gateway-versions-and-packages).
