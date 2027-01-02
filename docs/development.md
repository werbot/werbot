# Development

How to build Werbot from source, load test data, and run the tests. The rules for commits are in [CONTRIBUTING.md](../CONTRIBUTING.md).

- [Requirements](#requirements)
- [Run from source](#run-from-source)
- [Local test data](#local-test-data)
- [Binaries and commands](#binaries-and-commands)
- [Web UI pages](#web-ui-pages)
- [API overview](#api-overview)
- [Background jobs](#background-jobs)
- [Docker image from source](#docker-image-from-source)
- [Tests](#tests)
- [Code generation and tools](#code-generation-and-tools)
- [CI](#ci)

## Requirements

- Go 1.27
- Bun 1.3
- Docker (local Postgres 18 and the compose stack)

## Run from source

```sh
make dev-db                      # Postgres 18 on localhost:27432 (postgres/password), Mailpit SMTP :27025, UI http://localhost:27825
(cd web && bun install)          # web/node_modules is required by `make proto`
make proto                       # buf lint + generate (Go and TypeScript)
make build                       # builds the UI, bin/werbot and bin/werbot-server
export WERBOT_SECRET_KEY="$(openssl rand -base64 32)"  # generate once and keep: it decrypts resource credentials and queued email jobs
WERBOT_ENV=development \
WERBOT_DATABASE_URL='postgres://postgres:password@localhost:27432/postgres?sslmode=disable' \
WERBOT_SMTP_HOST=localhost WERBOT_SMTP_PORT=27025 WERBOT_SMTP_FROM=werbot@localhost \
WERBOT_PUBLIC_URL=http://localhost:8080 ./bin/werbot-server server
```

`make dev-db` keeps the PostgreSQL image that Docker already has. When the server or the tests stop with `PostgreSQL 18.6 is too old`, run `docker compose -f deploy/docker-compose.test.yaml pull testdb` and `make dev-db` again.

## Local test data

`scripts/migrate` runs goose migrations on request against `MIGRATE_DATABASE_URL`, by default the `werbot_dev` database of `make dev-db` (created on first use):

```sh
scripts/migrate dev up           # schema (migrations/) and test data (fixtures/migration/)
scripts/migrate dev reset        # drop everything, then apply both again
scripts/migrate test status      # test data only: up, up1, down, down1, redo, status, create <name>
scripts/migrate status           # schema only, same actions
```

The test data is one organization with 20 users and pending invites, teams, 21 resources and presets, access bindings, requests in every state, grants, locks, command, path, terminal and MFA rules, class overrides, a custom policy, agents with runs and a profile, CLI sessions, SSH keys, enrolled hosts and host join tokens, audit sinks and a secret store; 138 finished sessions and 160 audit events fill several pages (50 rows a page; the page is in the link, `?page=N`). Every user signs in with the password `werbot-password`: `owner@example.com` (owner and instance admin), `admin@example.com` and `user08@example.com` (admins), and `alice`, `bob`, `carol`, `dave`, `eve`, `user09`…`user20` at `example.com` (members). Resources have no credentials, and there are no extra gateway pools and no SSO providers: these hold values sealed with `WERBOT_SECRET_KEY`, so add them in the UI. Audit events stay in the current month (earlier months have no partition). A server that ran on the database marks it as set up (`installation.setup_at`): after `scripts/migrate test down` create an account with `werbot-server setup`. Test data has its own goose table `goose_db_version_test` and goes only to a database on localhost. Run the server against it with `WERBOT_DATABASE_URL='postgres://postgres:password@localhost:27432/werbot_dev?sslmode=disable'`. `goose` is taken from `PATH`, else run with `go run` at the version in `go.mod`.

`WERBOT_ENV=development` is for local plain-http runs: the session cookie is `werbot_session` without `Secure`, STARTTLS is used only when the SMTP server offers it (Mailpit does not), and without SMTP the log shows the full email text with reset and invite links. Production mode uses `__Host-werbot_session` with `Secure`, which browsers drop over plain http on any host but `localhost` (Safari drops it on `localhost` too).

## Binaries and commands

Two binaries. `./bin/werbot-server <server|gateway|web|migrate|setup|invite-owner|detach-organization|healthcheck|version>` runs the server side. `./bin/werbot <login|logout|status|ls|ssh|ssh-config|proxy|connect|request|requests|approve|deny|agents|agent|mcp|host|version>` is the client. `werbot-server` runs on Linux and macOS only; `werbot` runs on Linux, macOS and Windows. The sections below name the server commands without the binary.

Server commands:

- `server` runs migrations (schema and River job queue) and creates the internal gateway CA and the ed25519 key that signs session recording manifests on first start, under an advisory lock. Then it serves the API (and the UI when embedded), the gateway tunnel on `WERBOT_GATEWAY_ADDR` and runs the River job client.
- `server --with-gateway` also runs a gateway instance in the same process. Each replica joins the system pool `local` of the oldest active organization with a system join token (max uses 1); before `Setup` it checks for an active organization every 5s. It reaches its own server over loopback (`http://127.0.0.1:<WERBOT_HTTP_ADDR port>`, tunnel `https://127.0.0.1:<WERBOT_GATEWAY_ADDR port>`), so both addresses must accept connections on 127.0.0.1: leave the host empty (`:8080`) or use `0.0.0.0` or `127.0.0.1`, not a single non-loopback IP. It keeps its identity in `WERBOT_DATA_DIR/gateway` (or `WERBOT_GATEWAY_DATA_DIR`) and reads the other `WERBOT_GATEWAY_*` variables ([docs/configuration.md](configuration.md#gateway-werbot-server-gateway)); it refuses loopback, link-local (including cloud metadata), multicast and unspecified targets and the resolved addresses of the database host unless `WERBOT_LOCAL_POOL_ALLOW_LOOPBACK=true` ([docs/configuration.md](configuration.md#embedded-gateway)), so a same-host database or `ssh` target needs that opt-in, while the host's LAN addresses stay reachable (this applies to the sessions of every resource type and to health probes); its metrics go to the server's `/metrics`. Database and enrollment errors before the instance is enrolled are logged and retried (the wait doubles up to 5 minutes, a new system token each time); a busy SSH port or a failure after enrollment stops the server. On shutdown the gateway drains its sessions before the server closes the tunnel, so allow `WERBOT_GATEWAY_DRAIN_TIMEOUT` plus about 60s for the stop (compose: `stop_grace_period: 90s`).
- Upgrade the server and every standalone gateway to the same release together: the server requires the session kind (`terminal`, `exec`, `stream`, `datagram`) that older gateways do not send, so their new sessions fail until they are upgraded.
- `gateway` runs a standalone gateway instance (`./bin/werbot-server gateway --help` lists the flags: `--server`, `--join-token`, `--data-dir`, `--ssh-addr`, `--proxy-protocol`, `--name`, `--idle-timeout`, `--http-addr`, `--drain-timeout`, `--max-sessions`, `--spool-max`, `--max-duration`, and the flag-only `--insecure-enroll`).
- `migrate` runs migrations (schema and River job queue) and exits.
- `setup` creates the first account and its organization on an installation without accounts ([docs/organizations.md](organizations.md#set-up-on-the-server)).
- `installation confirm --by <email of an instance admin>` confirms that the database and the address of its environment are those of the installation, for a server that found others at its start or before a planned change. The first run shows what has changed and what follows and prints the command with the code that confirms exactly this change; it exits with 1.
- `web` serves the UI and proxies the API and `/mcp` to a separate `server`.
- `version` prints the build version.
- `healthcheck` probes `GET http://<WERBOT_HTTP_ADDR>/healthz` of a local server for 3s (empty or unspecified host becomes `127.0.0.1`) and exits 0 on `200`, 1 otherwise; it reads no other config, so it works without `WERBOT_DATABASE_URL`.

Client commands:

- `connect` opens local ports that reach `tcp`, `udp` and other port resources through a gateway ([docs/connect.md](connect.md)); `connect --vnet` gives each resource an address and a name `<resource>.<org>.werbot` instead (Linux and macOS, root or `CAP_NET_ADMIN`; [docs/vnet.md](vnet.md)).
- `request`, `requests`, `approve`, `deny` ask for just-in-time access to a resource, list requests and decide them ([docs/cli.md](cli.md#access-requests)); `ls` marks resources you can only request with `ACCESS` `request`.
- `login`, `logout`, `status`, `ls`, `ssh`, `ssh-config` sign the CLI in with a browser or device flow, keep a profile and a short-lived SSH certificate in `WERBOT_HOME`, and open sessions with the system `ssh` ([docs/cli.md](cli.md)); `connect` uses the profile when there is one. `proxy` connects stdin and stdout to a gateway (over SSH or its WebSocket URL) for an OpenSSH `ProxyCommand`.
- `mcp`, `agent run`, `agents` run an AI agent as a run of your account (MCP on stdio, or a program with `ssh` set up) and manage your agents and agent profiles ([docs/agents.md](agents.md)).
- `host enroll`, `host renew`, `host status` run on an SSH host (Linux, root): enroll it with a host join token, install the target CA and a host certificate into sshd, and renew the certificate daily ([docs/ssh-ca.md](ssh-ca.md#enroll-a-host)).

## Web UI pages

- Web UI `/resources/gateways` (owners and admins): **Add gateway** (`/resources/gateways/new`) creates a pool and prints the install command of the Linux, Docker and Kubernetes tabs with a token for one gateway ([gateway-install.md](gateway-install.md)); the page lists the pools, shows their instances (online within 45s of the last heartbeat), the relay switch and the version status, and manages join tokens. "Create join token" shows the `WERBOT_GATEWAY_JOIN_TOKEN=<token> werbot-server gateway --server <origin>` command once (the env form keeps the token out of `ps` output and shell history); the token is not shown again. The resource form shows a pool select when more than one pool exists.
- Web UI `/activity/sessions` (every user; members see only their own): session list filtered by status and period (owners and admins also by user and resource) and, per session, its details, the recording integrity badge (`Recording verified` when `X-Werbot-Recording-Verified` is `true`, a failure banner otherwise, a notice while the recording is unfinished, and beside it a warning when the last part may be missing, because the gateway did not report the end or could not keep the recording: `end_unknown`, [failure-modes.md](failure-modes.md#end-reasons)) and an asciinema player of `/api/recordings/{session_id}.cast`; `postgres` sessions show a filterable table of `/api/recordings/{session_id}.querylog` instead, see [docs/databases.md](databases.md). The list shows the command a session ran with its classes and bytes up and down; the details add kind, target and, for datagram sessions, datagram counts. The resource pages offer `telnet`, `tcp` and `udp` forms (port ranges like `22, 8000-8100`), idle timeout and max duration in minutes, a health dot, connect hints per session kind, and ports on bindings of `tcp` and `udp` resources.
- Web UI `/activity/requests` (every user): new request (resource, duration, reason, break-glass), tabs My requests, To approve (with the pending count) and All (owners and admins), approve and deny with a comment, grants with revoke and break-glass review. `/policies/approvals` and `/activity/locks` (owners and admins) manage approval policies and locks.
- Web UI `/activity/audit` (owners and admins): the audit log filtered by action, actor and period; the filter lives in the query string (`/activity/audit?action=session&actor=<user id>&from=YYYY-MM-DD&to=YYYY-MM-DD`, `to` inclusive). A click on an event opens its fields and `data`.

## API overview

The API covers identity (auth, profile, SSH keys, members, teams) and, for owners and admins:

- `ResourceService`: resources of registered types (`ssh`, `telnet` (default port 23, login optional, `password` credential), `tcp` (host plus 1–16 non-overlapping port ranges), `udp` (like `tcp` plus `flow_idle`, default `2m`, allowed `1s`–`1h`); `tcp` and `udp` take no credentials) with labels, optional per-resource `idle_timeout` (`1m`–`24h`) and `max_duration` (`1m`–`168h`; unset means the gateway default), a `health` state (`healthy` when an online gateway instance of the pool probed the resource successfully within 3 minutes, `unhealthy` when all such fresh probes failed (with the latest error), otherwise `unknown`), write-only credentials (sealed with `WERBOT_SECRET_KEY`) and pinned SSH host keys.
- Gateway health checks: each pool resource with an endpoint (types `ssh`, `tcp`, ...; not `udp`, not with `NoHealth` or an empty host) is probed by 2 gateway instances chosen by rendezvous hashing over the online instances of the pool. A probe is a TCP connect (timeout 5s, at most 8 at a time) to the host and the first port of each range, first pass at start, then every 60s ±20%. Each pass sends every result. A probe makes the same address check as a session and uses its dialer, so with local targets denied a loopback target reports `unhealthy` with the name of the setting, and the gateway logs a warning with the resource. Metric: `werbot_gateway_health_checks_total{result="ok"|"fail"}`.
- `AccessService`: bindings that grant a user or team one resource or every resource matching a label selector. A binding may list up to 16 target ports or ranges (`ports`, 1–65535, no overlap): stream and datagram sessions (TCP, UDP, `ssh -L`) then reach only those ports, while terminal and exec sessions are not restricted. A binding without ports allows every port of the resource.
- `ApprovalPolicyService` (owners and admins): approval policies that say who may request access to which resources, who approves and how (`manual` or `auto`, `max_duration`, `require_reason`, `four_eyes`, `break_glass`) ([docs/jit.md](jit.md#approval-policies)).
- `AccessRequestService` (every member): access requests, approvals, grants and break-glass reviews. Nobody approves a request they made themselves (a sponsor may approve their agent's only while nobody else can, never with `four_eyes`), and a pending request that times out is `expired`, never approved ([docs/jit.md](jit.md#access-requests)).
- `LockService` (owners and admins): locks on a user, team, resource, grant, CLI session, agent, agent run, the agents of a user or all agents; a lock beats every binding and grant and ends matching sessions, usually within 2 s ([docs/jit.md](jit.md#locks)).
- Organization settings (owners and admins, web UI `/settings`): CLI session lifetimes, grant and request lengths, `lock_mode` and `mask_output` (`agents` by default, `all` or `none`: whose exec output the gateway masks) ([docs/jit.md](jit.md#organization-settings)).
- `PolicyService`: per-resource network, country and schedule (UTC) rules, and `CheckAccess` to test a decision (optional `port`; 0 tests a terminal or exec session). Decisions use Cedar and fail closed.
- `PolicyService` command policies (owners and admins, web UI `/policies/commands` and `/policies/custom`): the gateway sorts each exec command and each SQL query into risk classes, and class overrides, command rules (`deny` or `approval`) and custom Cedar policies decide it; a command under `approval` waits until an approver decides on `/activity/requests`. Details: [docs/policies.md](policies.md).
- `PolicyService` folder and terminal rules (owners and admins, web UI `/policies/paths` and `/policies/terminal`): folder rules limit the paths a command may touch, and terminal rules open interactive shells as a command console that checks every line, or refuse them ([docs/policies.md](policies.md#folders)).
- `AgentService`, `AgentProfileService` (web UI `/activity/agents`): agents with their limits and status, runs with their timeline (tool calls, sessions, approvals, denials), resume and end, and agent profiles for another OS user or a container ([docs/agents.md](agents.md)).
- `AppService`: `OpenApp` gives a browser the URL to open a `site` web application: the login page of the application, or, with the `state` of the browser that started the login, its callback with a one-time code. Any principal that may connect to the resource gets the login URL; a login code (with `state`) is issued only to a browser session, so a CLI or agent token gets none ([apps.md](apps.md#sign-in)). `OpenAppToken` gives a token to a client that cannot sign in with a browser, so far `werbot kube`; an agent gets none ([kubernetes.md](kubernetes.md#tokens-sessions-and-access)). `GetOIDCClient`, `SetOIDCClient`, `RotateOIDCSecret` and `DeleteOIDCClient` (owners and admins, fresh MFA for a change) manage the client with which an application signs people in through Werbot; `OAuthConsentService.ApproveAppAuthRequest` approves such a sign-in from a browser session ([idp.md](idp.md)). `GetSAMLIdP` (owners and admins) and `RotateSAMLKey` (owners, fresh MFA) serve the SAML identity provider of the organization, and `OpenConsole` signs a browser session in to a `gcp_console` or `azure_portal` resource ([idp-consoles.md](idp-consoles.md)).
- `SessionService`: session list (filters by user, resource, period, status; paging; each session carries its `kind` (`terminal`, `exec`, `stream`, `datagram`, `http`), `target`, the `command` it ran (if any) with its classes, and byte and datagram counters), session card and `VerifyRecording` (hash chain and signature check; `end_unknown` tells that the last part may be missing although the chain is whole). Members see only their own sessions. `TerminateSession` ends a running session within 2 seconds and answers whether the gateway has ended it (owners and admins any session, a member their own; the user sees `Session closed: terminated`, the reason stays in the audit log). `ModerateSession` (fresh MFA) gives a moderate ticket for a session the moderation module lets the caller moderate ([docs/web-terminal.md](web-terminal.md#moderation)).
- `IdentityProviderService` (owners and admins, web UI `/people/sso`): OpenID Connect single sign-on with claims mapping to teams and roles, verified-email linking and an hourly IdP check that ends sessions of users the IdP refused ([docs/sso.md](sso.md)).
- `AuditSinkService` (owners and admins, fresh MFA, web UI `/settings/audit-export`): audit export to a SIEM through webhook, syslog over TLS and OTLP sinks in native, CEF or OCSF 1.9.0 format, with a test delivery, a cursor reset and a failing-sink banner ([docs/audit-export.md](audit-export.md)).
- `MFAService`, `MFAChallengeService` (web UI `/profile/mfa`, `/policies/mfa`): TOTP, passkeys and recovery codes; `require_mfa` off, admins or all; MFA rules that ask a second factor on SSH and in the web terminal; fresh MFA for admin actions; rate limits on login, password reset, MFA and the token endpoint ([docs/mfa.md](mfa.md)).
- Web terminal and live view (web UI buttons **Open terminal**, **Watch**, **Terminate**): WebSockets `GET /api/terminal?resource=<name>&cols=&rows=` and `GET /api/sessions/{id}/live`, only with a session (cookie or a person's CLI token) and the `Origin` of `WERBOT_WEB_URL`, never for agent tokens. The terminal goes through the gateway like SSH (same access rules, recording and audit, `front: web`); the live view is read-only and audited as `session.observe`. Server replicas bridge streams over the mTLS listener `WERBOT_INTERNAL_ADDR` (default `:8444`). Details, close codes and limits: [docs/web-terminal.md](web-terminal.md).
- `GET /api/recordings/{session_id}.cast` (session cookie): the session recording as one asciicast v2 file, for anyone who may see the session. The header `X-Werbot-Recording-Verified` is `true` only when the served bytes passed the hash chain and signature check; an active, unfinished or tampered recording is served as far as it goes with `false`. The header `X-Werbot-Recording-End-Unknown` is `true` when the last part may be missing, because the gateway did not report the end of the session or could not keep the recording. The response is an attachment (`<session_id>.cast`, `nosniff`); a chunk that inflates past 1 MiB (a gateway writes at most 64 KiB) ends the stream there. A session without a recording, or one the caller may not see, is `404`; an unreachable recording store is `503`. A replica runs at most 8 replays from the storage of the installation at once, at most 4 of them for one organization ([scaling.md](scaling.md#postgresql)); the next one waits up to 5 seconds for a place, then it gets `503` `replay busy, try again` with `Retry-After: 5`. The server checks the whole recording before it sends the headers, so a very large recording replayed through `werbot-server web` can hit its 30 s upstream header timeout (`503`).
- `AuditService`: read-only event journal (`ListEvents`, `GetEvent`) for owners and admins; other roles get `permission_denied`. `ListEvents` filters by `action` (a domain such as `session` matches `session.*`, a full action matches itself), actor, target and period `[from, to)`, newest first, `page_size` 50 by default and 200 at most (a larger value is clamped). Events without an organization are never shown. `session.start` events carry the session's `kind` and `target` in `data`.
- `GatewayService`: gateway pools, their instances and join tokens. A gateway joins with `GatewayEnrollService/Enroll` (the join token is its only credential) and then talks to the server only over the mTLS tunnel (`https://<WERBOT_PUBLIC_URL host>:<WERBOT_GATEWAY_ADDR port>`). The server never connects to a gateway.
- `HostService` (web UI `/resources/hosts`, tabs Hosts and Join tokens at `/resources/hosts/tokens`): host join tokens, enrolled SSH hosts with their certificates, and revocation; `Enroll`, `BeginRenew` and `Renew` are public and authorized by the join token or the host key's signature. `CAService` (web UI `/resources/ca`): the target and host CAs of the organization and their rotation ([docs/ssh-ca.md](ssh-ca.md)).

Modules built on `sdk` can call `Host.Subscribe(channel, fn)` in `Init` to receive Postgres NOTIFY on the server's shared LISTEN connection (the payload is unauthenticated: validate it).

## Background jobs

Maintenance jobs run on the River `maintenance` queue: `session.end_lost` (every 30s) closes sessions of gateways that stopped reporting, `gateway.gc` (hourly) removes instances whose certificate expired over 24h ago and join tokens expired over 7 days ago, `gateway.version_fanout` (daily, a system job) queues `gateway.version_notice` for each organization that has a gateway rated below `ok` (seen within 7 days), and `gateway.version_notice` emails its owners at most every 7 days ([gateway.md](gateway.md#versions)), `approval.expire` (every minute) marks pending requests past their deadline `expired`, `agent_run.expire` (every minute) ends agent runs past their expiry, `usage.prune` (daily, a system job) deletes the activity marks older than 400 days ([usage.md](usage.md#who-is-active)), `host_cert.expiry` (hourly) emails owners and admins once about host certificates that expire within 7 days.

`approval.mail` (one for each new request) and `approval.mail_summary` (at the end of every 2 minutes in which a request had no email of its own) are jobs of an organization in the `email` queue (the summary of a chat channel: in the `default` queue, so that a mail server that hangs does not hold it up). They decide which `access_request` emails go at once and which become a summary ([docs/jit.md](jit.md#access-requests)). For a chat channel that has sent its share of messages `approval.mail_summary` queues a `notify.channel` job instead of an email ([docs/jit.md](jit.md#chat-approvals)). River works password resets, invitations, confirmations of an account, break-glass emails and emails about an emergency support access before all other jobs of that queue.

`support.expire` (every minute, a system job in the `default` queue, which it shares only with the summaries of the chat channels) closes support requests that nobody decided about in time, and support accesses whose time is over or whose person has lost the right to support others, or was signed out by an organization of their own or by a password reset. It asks the gateways to end the live sessions that are left, and marks a request whose email the queue has given up. Each request has transactions of its own. The job takes the requests in turn and asks up to 2,000 sessions of one to end in each turn, so an access with very many sessions does not hold up the others. The access itself does not wait for the job: an expired or disabled temporary membership opens nothing.

The River `recordings` queue (2 workers) runs the jobs that wait for the buckets of organizations, up to 9 minutes each. `recording.retention` (daily) deletes the recordings that are due. `recording.lock` (once per recording, queued when a recording finishes while a module adds recording lock hooks) asks the hooks to lock it and keeps its `retain_until`; it runs in `recordings_own` (4 workers, 2 of them for one organization) when the recording lies in the own bucket of its organization. River retries it on a hook error, and the audit log of the organization gets `recording.lock_delayed` at the 5th attempt and `recording.lock_given_up` at the last one.

`querylog.ingest` (once per query log chunk, queued when the server accepts the chunk) writes the lines of the chunk to `query_event`. It runs in the River queue `export` (4 workers, shared with `audit.export`), and in `querylog_own` (2 workers) when the recording lies in the own bucket of its organization.

`orglife.export` (once per export of an organization) writes the archive of `internal/orglife/README.export.md` into the storage of the organization, encrypted. It runs in the River queue `org_export` (1 worker), and in `org_export_own` (2 workers) when the organization has an own bucket; a job that is in the wrong one of the two queues when it starts moves to the other. An attempt may take 6 hours, longer than `jobs.RescueStuckJobsAfter`: the `Timeout` of the worker keeps River from starting it twice. After 5 failed attempts the export is `failed` and the audit log of the organization gets `org_export.failed` with a code; an attempt that takes too long or meets a full disk (`disk_full`) is the last one, and so is one that fails with `key_lost` while nothing but ready exports needs the lost key. The transaction that makes an export `ready` sets the older ones with the same `enc_key` to `expired`, except the one with the fewest skipped recordings that can still be opened, writes their successor into `org_export.replaced_by` and queues their purge.

`orglife.purge` (hourly, a system job in the `maintenance` queue) makes exports whose 7 days are over `expired` and those that no job will finish `failed` with the code `interrupted`, and deletes the objects of expired and failed exports from the storage of the installation. For objects in an own bucket it queues `orglife.purge_own`, one job for the organization in `org_export_own`. An object that cannot be deleted, or that a lock keeps, stays in `org_export.object_key` and is tried again an hour later. Then it purges deleted organizations whose date has come (`internal/orglife/purger.go`), up to 5 minutes for each. Old exports get at most 3 of the 9 minutes of a run. When only time is missing, the job comes back after a minute.

`orglife.idle` (on start, then daily, a system job in the `maintenance` queue) warns the owners of [idle organizations](organization-data.md#idle-organizations-in-a-cloud) in a cloud and deletes these organizations later. Its memory is the audit log: `instance.idle_count` of the first run and `organization.idle_notice` of each letter. `orglife.idle_notice` (one for each owner, in the `email` queue behind all other emails) sends the letter itself instead of queuing a `send_email` job, because its event may be written only after the mail server has accepted the letter. River tries it 10 times within about four hours. While it waits, `orglife.idle` neither queues another one nor deletes the organization.

Background jobs on the River `feeds` queue (one worker) need outbound HTTPS from the server:

- `blocklist.refresh` (on start, then daily) downloads the FireHOL level 1 list from `raw.githubusercontent.com`; listed IPs are always denied.
- `geoip.refresh` (on start, then daily at 04:00 UTC) downloads the monthly country database from `WERBOT_GEOIP_URL`, by default DB-IP Country Lite from `download.db-ip.com`; MaxMind GeoLite2 and IPinfo Lite also work ([configuration.md](configuration.md#geoip-database)). The database is stored in Postgres (no files on disk), and every server loads it on start. Without it, country rules deny. IP geolocation by [DB-IP](https://db-ip.com) (default database).

A failed download keeps the previous data.

## Docker image from source

```sh
docker build -f deploy/Dockerfile -t ghcr.io/werbot/werbot:dev .
cd deploy && cp .env.example .env
```

Fill `.env` as in [docs/install.md](install.md#docker-compose) with `WERBOT_VERSION=dev`, then run `docker compose up -d --wait`.

## Tests

Start the local database first: `make dev-db`. It allows 200 connections, since tests run side by side; `make dev-db` recreates an older container to apply that. The fast checks run on any machine; the stands need Docker and free ports.

| Command | What it runs | Needs |
|---|---|---|
| `make test` | Go unit and integration tests | `make dev-db`; `TESTDB_PORT` picks another local Postgres, `TESTDB_KEEP=1` keeps the database of a failed test |
| `(cd web && bun run test:unit)` | Vitest unit tests of the web UI | Bun |
| `make lint` | linters | Go, Bun |
| `make tenancy` | cross-tenant cases of every `werbot.v1` RPC (`test/tenancy`); CI job `tenancy` | `make dev-db` (localhost:27432) |
| `make e2e` | Playwright browser e2e | `make dev-db`, Go, ssh, ssh-keygen |
| `make e2e-network` | SSH, telnet, TCP and UDP through a gateway pool, then the CLI | Docker |
| `make e2e-databases` | connector tests against real databases | Docker, free ports |
| `make e2e-audit` | audit export to an OTel Collector and rsyslog | `make dev-db`, Docker, free ports |
| `make e2e-vault` | secret stores against OpenBao and Vault | `make dev-db`, Docker, free ports |
| `make e2e-cluster` | scenarios on 2 server, 2 web and 2 gateway replicas | Docker, ssh, Go |
| `make e2e-upgrade` | upgrade from a release image, then downgrade by restore | Docker |
| `make compat` | gateways of the two previous releases against the current server, and a third that must be refused | Docker |
| `make e2e-install` | `install.sh` on clean Debian, Ubuntu and Rocky machines with systemd, against the server of this tree and a local signed repository; runs `make packages` when `dist/` has none | Docker, Go, bun |
| `make helm-check` | lint, render and refusals of the gateway chart | Helm |
| `make packages` | the deb and rpm packages of a snapshot build, into `dist/` | Go, bun |
| `make pkg-check` | the scripts of the packages and the content of the four packages in `dist/` (run `make packages` first), in throwaway containers | Docker |
| `make pkg-repo-local` | builds the repository from `dist/` with a throwaway key and checks it the way `apt` and `rpm` do, tampered copies included (run `make packages` first); `PKG_BASE=ubuntu:24.04` uses the tools of the release runner | Docker |
| `make redteam` | red-team scenarios (Go and browser SSO) | `make dev-db`, Docker |
| `make e2e-kind` | the kubernetes connector on a kind cluster | linux/amd64, `make dev-db`, Docker |
| `make redteam-kube` | the red-team scenarios that need that cluster | linux/amd64, Docker |
| `make load` | load tests L1–L6 (manual) | Linux, Docker, Go |
| `make bench-hot` | hot-path budgets of the database connectors and of `dbx.InOrg` | `make dev-db` |
| `make fuzz` | Go fuzz targets | Go |
| `make api-breaking` | API stability check | buf |
| `make deps` | govulncheck and the license allow-list | Go |

### Unit tests and lint

- `make test` runs the Go unit and integration tests; it needs `make dev-db`.
- `(cd web && bun run test:unit)` runs the Vitest unit tests of the web UI.
- `make lint` runs the linters.

### Browser e2e

`make e2e`: Playwright e2e on DB `werbot_e2e`, no internet feeds (the server runs with `HTTPS_PROXY` pointing at a closed port; needs `make dev-db`, Go, ssh and ssh-keygen; first run: `cd web && bunx playwright install chromium`).

`make e2e` starts `werbot-server server --with-gateway` (gateway SSH on `127.0.0.1:2222`, a fresh `WERBOT_DATA_DIR` per run) and the SSH target `go run ./internal/e2e/sshtarget` on `127.0.0.1:2022`; both ports must be free.

### Network e2e

`make e2e-network`: Docker Compose e2e: SSH, telnet, TCP and UDP through a gateway pool to targets on an internal-only network, then the werbot CLI.

`make e2e-network` needs docker, curl, jq, ssh, ssh-keygen, Go, nc and dig. It builds the `werbot-e2e:local` image and the TCP/UDP echo target (`internal/e2e/echotarget`, into the gitignored `deploy/e2e/.bin`), publishes ports `8080`, `8081` and `2222` on localhost, and removes the `werbot-e2e` project (containers, networks, volumes) on exit. The targets sit on the internal-only network that only the gateway pool joins: an OpenSSH server, a busybox `telnetd` with a real `/bin/login` (`router`), the echo target on TCP and UDP port 7 (`echo`) and CoreDNS answering `probe.werbot.test` (`dns`). The scenario checks SSH through the pool and a gateway restart; a telnet session through the SSH bridge (the router password never reaches the user, the session is `terminal` and its recording verifies); `werbot connect` with `echo`, `router` and `dns` on `127.0.0.1:10007`, `10023` (telnet stream with autologin) and `10053` (UDP, two flows); a forward to a port outside the resource refused and audited as `session.deny` with `target_not_allowed`; and the health of the TCP and telnet resources turning `healthy` within 180s while the UDP one stays `unknown`. Then `deploy/e2e/cli.sh` sets the pool's SSH address, runs `werbot login --device` (the code approved over the API), `werbot ls`, `werbot ssh` and OpenSSH through `werbot ssh-config`, revokes the CLI session and expects the next `werbot ssh` and OpenSSH connection to fail and the audit log to hold `cli.login` (`flow` `device`) and `cli_session.revoke`. It also uses local ports `10007`, `10023` and `10053`.

### Database connectors

`make e2e-databases`: connector tests against the databases stand (deploy/e2e/databases.yaml: PostgreSQL 18 with TLS on 127.0.0.1:15432, MySQL 8.4 on 127.0.0.1:13306, MariaDB 11 on 127.0.0.1:13307, Redis 8 on 127.0.0.1:6380 (TLS on 6381), MongoDB 8 as a one-node replica set on 127.0.0.1:27018 and Elasticsearch 9 on 127.0.0.1:9201); needs docker and the free ports 15432, 13306, 13307, 6380, 6381, 27018 and 9201.

`make e2e-databases` starts the compose project `werbot-databases`, runs the connector tests named `*Real*` with `WERBOT_TEST_POSTGRES=127.0.0.1:15432` (without it they skip), then the `mysqlconnector` tests with `WERBOT_TEST_MYSQL=127.0.0.1:13306`, `WERBOT_TEST_MARIADB=127.0.0.1:13307` and `WERBOT_TEST_MYSQL_CLIENTS=1` (the `mysql` and `mariadb` command-line clients run in docker) then the `redisconnector` tests (with the Redis 8 command table test of `internal/connector/redis`), the `mongoconnector` tests and the `esconnector` tests with `WERBOT_TEST_REDIS=127.0.0.1:6380`, `WERBOT_TEST_REDIS_TLS=127.0.0.1:6381`, `WERBOT_TEST_MONGO=127.0.0.1:27018`, `WERBOT_TEST_ES=http://127.0.0.1:9201` and `WERBOT_TEST_NOSQL_CLIENTS=1` (`redis-cli`, `mongosh` and `curl` run in docker), then the `stream` scenarios of `TestHotPathRedis`, `TestHotPathMongo` and `TestHotPathES` with `HOT_BUDGET=1` against the stand's databases (Linux only: at least 90 % of the direct bytes/s), and removes the project with its volumes at the end, also after a failure. The stand's TLS material in `deploy/e2e/databases/tls` is test-only; `deploy/e2e/databases/gencerts.sh` regenerates it. `make e2e-databases DB="redis mongo"` starts and tests only the named databases (`postgres`, `mysql` with MariaDB, `redis`, `mongo`, `es`; default all). CI runs it as the `databases` job, one runner per database.

### Recordings Object Lock

`make test-s3lock` starts the compose project `werbot-s3lock` (SeaweedFS 4.48 on 127.0.0.1:18333, deploy/e2e/s3lock.yaml), runs the recstore Object Lock tests with `WERBOT_TEST_S3LOCK=http://127.0.0.1:18333` (without it they skip; a non-loopback value fails), each run on buckets of its own, and removes the project with its volume, also after a failure. CI runs it as the `s3-lock` job.

`TestExportSmallDisk` fills a disk for real and is skipped without `WERBOT_TEST_SMALL_DIR`, a directory on a file system of its own with 4 to 64 MiB. It is the only test that notices when an export holds on to its disk space. Run it on Linux as root after a change of `internal/orglife/archive*.go` or of the file store:

```bash
mkdir -p /mnt/werbot-small && mount -t tmpfs -o size=24m tmpfs /mnt/werbot-small
WERBOT_TEST_SMALL_DIR=/mnt/werbot-small go test -count=1 -v -run TestExportSmallDisk ./internal/orglife/
umount /mnt/werbot-small
```

### Audit export and secret stores

- `make e2e-audit`: audit export e2e against an OTel Collector and rsyslog stand (deploy/e2e/audit-export.yaml): OTLP and syslog over TLS delivery, also across a server restart; needs `make dev-db` and the free ports 14318, 16514 and 26514.
- `make e2e-vault`: secret store e2e against OpenBao 2.7 on 127.0.0.1:18200 and Vault 2.2 on 127.0.0.1:18201 in dev mode (deploy/e2e/vault.yaml, project werbot-vault, removed at the end, also after a failure): the provider tests (the four login methods, KV v1 and v2, mount checks, a namespace on OpenBao, token renewal, no value cache, a store going down), then the in-process `TestE2EVault*` against OpenBao (workload JWT login and an SSH session with a referenced password, a store going down, a missing reference, a postgres session and its query log, no secret in logs, audit or the query log); needs `make dev-db` and the free ports 18200 and 18201, and the stand calls back to the tests on the host through host.docker.internal.

### Cluster

`make e2e-cluster`: Go scenarios (test/cluster, tag `cluster`: topology, cross-replica login, binding propagation, bootstrap, GeoIP reload, Postgres restart, Postgres failover to a streaming standby, shared pool host key, replica kill, lost instance, gateway max sessions, servers down fail-closed, S3 outage, join token revocation and exhaustion, separate web UI behind `werbot-server web` replicas, `werbot connect` TCP and UDP through the pool with an instance kill; phase 2: web terminal, live view and terminate across replicas, a killed bridge replica, relay unavailable when the internal listener is down, command approval on the other replica, grant expiry while a replica is killed, the agent action limit across replicas, `werbot login --device` through a separate web replica; phase 3: remote MCP, audit export, target CA and plan approval across replicas, scenarios 21–24) on a stand of 2 server, 2 web and 2 gateway replicas behind nginx.

`make e2e-cluster` needs docker, ssh and Go. It builds the `werbot:cluster` image and runs `go test -tags cluster ./test/cluster/...` against the compose project `werbot-cluster` (override with `CLUSTER_PROJECT`): Postgres, SeaweedFS (S3 recordings), `server1`/`server2`, `web1`/`web2`, nginx and the gateway pool `gw1`/`gw2`, with the targets on an internal-only network. Every published port is an ephemeral port on `127.0.0.1`; the networks use the fixed subnets `10.231.0.0/24` and `10.231.1.0/24`, so run one stand per host at a time. The stand is removed at the end; on failure its logs go to `test/cluster/compose.log` (gitignored, test-only credentials). It also builds `werbot` for the host into the gitignored `test/cluster/.bin`: the `werbot connect` scenario carries TCP to the echo target and DNS to CoreDNS on free local ports, checks the `stream` and `datagram` sessions and the health probes of both instances, then kills the instance of the DNS session and expects DNS to answer again within 30 s. `CLUSTER_BIN_DIR` moves the builds and certificates out of `test/cluster/.bin` (the Enterprise stands use the core module read only from the module cache), `SERVER_IMAGE` replaces the `werbot:cluster` image of the servers and web replicas, and `cluster.Options.Files` adds compose files after the core ones. `go test -tags cluster -short ./test/cluster/` runs only the harness unit tests, without docker. The failover scenario adds `test/cluster/pg-ha.yaml` (a standby, and servers with both hosts in `WERBOT_DATABASE_URL`) to the running stand and takes it away at its end; the other scenarios run without it. The lost-instance scenario waits up to 3 minutes for `gateway_lost`, after both server replicas have run for 2 minutes; the S3 outage scenario stops SeaweedFS for 1 minute. `go test ./...` without the tag skips `test/`. `make e2e-cluster CLUSTER_SHARD=2/3` runs only the second of 3 shards of the tests (sorted by name, test `k` goes to shard `k mod 3`; see `scripts/shard.sh`). CI runs it as the `e2e-cluster` job, one runner and stand per shard, on every push and pull request to `main` (60-minute limit; on failure `compose.log` is uploaded as the `e2e-cluster-logs-<shard index>` artifact).

`make test-app` runs the tests of `internal/app` (about 25 minutes); it needs the dev database (`make dev-db`). `make test-app APP_SHARD=2/4` runs only the second of 4 shards: the list comes from `go test -list` (Test, Example and Fuzz functions), test `k` goes to shard `k mod 4` (`scripts/test-shard.sh`), and the run fails when a shard would be empty or the shards together are not the whole list. CI runs the package as the four `go-tests (app i/4)` jobs, one runner and Postgres per shard; `go-tests (rest)` runs the other packages.

### Load tests

`make load`: manual load tests L1–L6 (test/load, tag `load`) on the same stand; L6 checks the phase 3 budgets (database overhead, vault connect, remote db_query, audit export); `make load LOAD_TESTS=L6` runs one; Linux only, results in test/load/README.md. The simulated gateways of the load tests report the version `load`, which a server with a release version refuses ([gateway.md](gateway.md#versions)): run them against a development build, as the stand's image is.

Stand description and the latest results: [`test/load/README.md`](../test/load/README.md). `make load` runs on Linux only (RSS and listening ports come from `/proc`; elsewhere it stops with `load tests need Linux (/proc)` before building anything) and needs docker, Go and `ulimit -n 65536`. Each test in `LOAD_TESTS` (default `L1 L2 L3 L4 L5 L6`) runs on a fresh `werbot-cluster` stand, removed after it; the stand logs of each failed test go to `test/cluster/compose.log`, under a `== <test>` line. L1: 5 000 SSH sessions through the pool, 1 KB/s each for 10 minutes, beside one `werbot connect` with 500 TCP connections at 1 KB/s (`-load.tcp`) and 100 UDP bindings on local ports `20000`+ at one datagram a second (`-load.udp`, one flow each); no errors (an echo missing for 10 s counts), connect p99 ≤ 1 s, spools empty and every session ended with its recording finished within 5 minutes, every recording verified. The mix ramps first and reaches steady state (every connection echoed once, bounded by mix size/`-load.rate` + 30 s; a timeout is a FAIL row) before the measured SSH ramp starts; the `mix ramp` row is a reference. The harness dials nginx on its bridge IP (`10.231.0.10`), not the docker-proxy published port. L2: 200 simulated gateway instances (tunnel stream only) enrolled by one join token in a pool of 10 000 resources, each bound to the user; a new binding reaches every instance within 30 s, p99 ≤ 5 s. L3: L1 with `server1` killed halfway; no session breaks. L4: 2 500 idle sessions per gateway for 5 minutes, each holding a gateway session slot; the gateways listen only on `2222` and `9090`. L5: agent `ssh_exec` calls through `werbot mcp` runs at 1 000 calls a minute, then web terminals relayed across the server replicas (criteria in [`test/load/README.md`](../test/load/README.md#l5-agents-and-relays)). L6: the phase-3 budgets of database sessions, the Vault connect, the warm remote `db_query` and the audit export on the stand with the phase-3 targets (criteria in [`test/load/README.md`](../test/load/README.md#l6-phase-3-budgets)). Every 5 s (L1 also through the drain) the test samples RSS against the budgets of 100 MB + 600 kB per active session, at least 200 MB (gateway with SSH sessions), 200 MB + 256 kB per active session (gateway in the loads without SSH clients; a UDP session with 32 flows takes about 512 KiB) and 300 MB + 64 kB per tunnel or relay stream (server), and Postgres connections per server replica (≤ `pool_max_conns` + 2). Each criterion prints a `RESULT | <load> | <metric> | <criterion> | <result> | PASS/FAIL` line. The SSH target and the TCP/UDP echo targets run in the test process and listen on the Docker bridge address (`host.docker.internal` of the gateways), so a host firewall must let the Docker networks reach it. A smaller run: `make load LOAD_ARGS='-load.sessions=100 -load.duration=1m -load.idle=1m -load.rate=50 -load.tcp=50 -load.udp=10 -load.instances=20 -load.resources=500'`. `Apps` (the https front of web applications: 1 000 sessions and 2 000 requests a second for 60 s on one gateway, added p99 ≤ 5 ms and an RSS of at most 200 MB + 256 kB per session) is not in the default list and needs `test/targets/apps.yaml` on the stand: `make load LOAD_TESTS=Apps`. `go test -tags load -short ./test/load/` runs only the helper tests, on any OS; CI runs it with `-race` in the `go-tests (rest)` job.

### Red team, compatibility and upgrade

- `make redteam`: red-team scenarios: Go (test/redteam, tag `redteam`) on the cluster stand, then the browser SSO scenario (web/redteam) with Keycloak (`make redteam-go` and `make redteam-sso` run one each, `REDTEAM_RUN` picks scenarios; CI runs them as the `redteam (go)`, `redteam (p3)` (phase 3 scenarios 7–11 and 13 on the cluster stand with `test/targets/phase3.yaml`), `redteam (p3-export)` (scenario 12, a server killed during an audit export) and `redteam (sso)` jobs); needs `make dev-db` and free ports 18080 and 18180; uses the `10.231.x` subnets of `make e2e-cluster`, so run one stand per host.
- `make e2e-kind`: the kind tests of `internal/app` (`KIND_TESTS`, default `^TestKubeE2E`) on a throwaway cluster with `kubectl` of each supported minor and the chart. It runs on linux/amd64 only. `KIND_NODE` picks the node image (default 1.36), `KIND_CLUSTER` the name (default `werbot-k4`). The cluster stays for `make redteam-kube`, which runs the red-team scenarios that need a real cluster (`TestKubeKind`); `kind delete cluster -n <name>` removes it. The workflow `.github/workflows/kind.yml` runs both on 1.35 and 1.36, on `main`, on demand and on pull requests that touch the connector, the policies, the approvals, the chart or the stand. The `redteam (go)` job runs the other `TestKube` scenarios.
- `make compat`: the gateways of the two previous minor releases (N-1, then N-2; the newest patch tag of each, without a suffix) against the current server on the cluster stand (test/compat, tag `compat`). The server is built as the next minor, so its version policy is on: N-1 is `ok`, N-2 `deprecated`, and a third container with N-3 must be refused. `COMPAT_FROM` (with `COMPAT_RANK=1|2`) runs one release; `GATEWAY_IMAGE`, when set, replaces the release image of the gateways. The checks include that the relay answers `404` for a pool of old gateways and that `gateway_min_version` lifts a refusal.
- `make e2e-upgrade`: upgrade from a published release image (UPGRADE_FROM, default the newest v1.2 release; v1.1.1 and v0.2.0 run their own tests) to the current build on a seeded database, then, except from v1.1.1, the documented downgrade by restore (test/upgrade, tag `upgrade`).

### Benchmarks and fuzzing

`make bench-hot`: hot-path budgets of the database connectors and of `dbx.InOrg` (TestHotPath* in HOT_PKGS) against `make dev-db`; run alone.

`make bench-hot` runs the `TestHotPath*` budgets of the packages in `HOT_PKGS` ([Makefile](../Makefile)) with `HOT_BUDGET=1` (without it the tests skip), one package at a time (`-p 1`) so one package's load does not skew another's tails. `TestHotPathBudget` (PostgreSQL), `TestHotPathMySQL` and the Redis, MongoDB and Elasticsearch `TestHotPath*` tests (against in-process fake servers; their `stream` scenario skips here and runs in `make e2e-databases` against the stand's database) interleave direct and proxied operations (`TestHotPathBudget` against the test database, `TestHotPathMySQL` against the in-process `mysqltest` server), 200 warm-up and 5 000 measured each; `simple` (`select 1`) and `prepared` add at most 0.1 ms at p50 and 0.5 ms at p99, `stream` (64 MiB of 1 KiB rows, median of 5) keeps at least 90 % of the direct bytes/s (MySQL: of a minimal relay to the same server in the same run), and 200 `connect`s add at most 30 ms at p99. `TestHotPathVaultFetchCachedToken` reads a credential reference with a warm Vault token against an in-memory KV v2: at most 1 ms per read, with 0 logins and 1 request per read. Each scenario passes on the best of 3 attempts. The `stream` scenario runs on Linux only: elsewhere a loopback relay is bound by syscalls. CI runs it as the blocking `bench` job on every push and pull request. `TestHotPathInOrg` (`internal/platform/dbx`) times 5 000 pairs of empty transactions, a plain `BEGIN` and a `dbx.InOrg`: the p99 of `InOrg` is at most 50 µs higher, best of 3 ([scaling.md](scaling.md#postgresql)). The machines of GitHub are slower and differ from run to run, so the `bench` job sets `HOT_RUNNER=github`: `TestHotPathInOrg` then has 75 µs, and `TestHotPathMaskJSON` (masking a JSON answer of 16 KiB) 200 µs instead of 150 µs. All other budgets are the same everywhere.

`make fuzz`: Go fuzz targets of the command classifier, the SQL classifiers (PostgreSQL and MySQL), the datagram frame, the stream frame, the PostgreSQL and MySQL protocol relays, the MongoDB wire messages, the Redis RESP reader and reply copier and the `vault://` credential reference parser; `make fuzz FUZZ_SHARD=2/4` runs the second of 4 shards of the targets (CI runs the 4 shards as the `fuzz` job matrix).

### API and dependencies

- `make api-breaking`: buf breaking against the last v1.* tag (before it, origin/main): the API stability check of docs/api-stability.md.
- `make deps`: govulncheck and the dependency license allow-list.

## Code generation and tools

```sh
make proto             # buf lint + generate (Go and TypeScript); needs web/node_modules
make sqlc              # regenerates internal/<domain>/dbq from migrations/ and internal/<domain>/queries.sql
make site              # builds the documentation site into `docs/site/dist` from `docs/`
make release-check     # goreleaser config check
make release-snapshot  # local snapshot build into dist/: archives, checksums and Docker images (needs docker and syft)
```

Go tools (buf, protoc-gen-go, protoc-gen-connect-go, sqlc) live in `tools/go.mod`: `go tool -modfile=tools/go.mod buf ...`. The first sqlc build compiles `pg_query_go` with cgo (needs a C compiler). Generated `dbq` code is committed and never edited by hand; CI fails when `go tool -modfile=tools/go.mod sqlc diff` is not empty.

## CI

Every Compose stand and image build of the tests pulls its images first, with `scripts/pull.sh`: up to 4 tries with pauses of 10, 30 and 60 seconds, because a registry sometimes answers `retry-after`. Only the pull is tried again, never the start of a stand or a test. An image that is there is not pulled again, but Compose 2 still asks the registry for an image with a digest. A new stand calls it too: `$(PULL)` in the [Makefile](../Makefile), `test/internal/imagepull` in Go.

CI (`.github/workflows/ci.yml`) keeps one run per pull request: a newer push cancels the run it supersedes. A draft pull request runs the cheap jobs (`go-checks`, `go-tests`, `windows`, `web`) and only those heavy jobs (`fuzz`, `bench`, `databases`, `e2e*`, `redteam`, `release-snapshot`) that failed or were cancelled in the previous completed run of its branch (read from the check runs of that run's commit); a heavy job runs whole, all of its matrix shards. A ready pull request and a push to `main` run every job, so iterate on a fix as a draft and mark it "Ready for review" for the full run. When the previous run cannot be read, the run is full. `gh run rerun <id> --failed` re-runs only the failed jobs of a run without a new push.
