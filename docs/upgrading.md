# Upgrading

## Versioning (1.x)

Werbot follows semantic versioning from `v1.0.0`:

- A `1.x` release keeps the public API compatible. An incompatible change of `werbot.v1` comes only in a new package `werbot.v2`, after the old part was deprecated for two minor releases ([api-stability.md](api-stability.md)).
- The server applies its database migrations at start ([Migrations](#migrations)); there is no manual step.
- A gateway runs the server's version N or the previous minor release N-1 ([Version skew](api-stability.md#version-skew)). Upgrade the servers first, then the gateways one instance at a time.
- Security fixes go to the current and the previous minor release. `0.x` releases are not supported ([security.md](security.md#supported-versions)).

## Release notes

### Kubernetes clusters

The `kubernetes` resource type is new ([kubernetes.md](kubernetes.md)). Migrations `01060` (child sessions) and `01062` (resource checks) run at server start. A pool serves clusters once every online instance runs this release.

### 1.0 → 1.1: client and server binaries

`werbot` is split into two programs. Check these changes before you upgrade:

- **`werbot-server`** runs `server`, `gateway`, `web`, `migrate`, `healthcheck` and `version`. Subcommands and flags are unchanged.
- **`werbot`** is now the client only: `login`, `logout`, `status`, `ls`, `ssh`, `ssh-config`, `connect`, `proxy`, `request`, `requests`, `approve`, `deny`, `agents`, `agent`, `mcp`, `host` and `version`. Client installs, `werbot host` and MCP setups keep working.
- **Docker image.** `ghcr.io/werbot/werbot` runs `werbot-server` by default and also carries the `werbot` client at `/werbot` (used by the MCP Registry entry). `ENTRYPOINT` is `/werbot-server`, `CMD` is `server`, and the healthcheck is `/werbot-server healthcheck`.
- **Change custom setups.** A compose file, Kubernetes manifest or systemd unit that runs `/werbot server`, `werbot server`, `werbot gateway`, `werbot web` or `/werbot healthcheck` must call `werbot-server` instead. Install `werbot-server` from the `werbot-server` archive ([install.md](install.md#binary)).
- **Change the 1.0 compose files first.** The stock `deploy/docker-compose.yaml` and `deploy/docker-compose.cluster.yaml` from 1.0 run `/werbot healthcheck`. In the 1.1 image `/werbot` is the client, so the container turns unhealthy and `docker compose up -d --wait` fails. Download the compose files from the 1.1 tag, or change the healthcheck to `/werbot-server healthcheck`, before you switch `WERBOT_VERSION`.
- **`werbot mcp` from the image.** The MCP Registry entry runs `werbot mcp` from the image with `--entrypoint /werbot` ([agents.md](agents.md#mcp-registry-docker)). Without that argument the image starts `werbot-server`.

### Vault and OpenBao

This release reads resource credentials from Vault and OpenBao through `vault://` references ([vault.md](vault.md)). Check these changes before you upgrade:

- **Upgrade every gateway before you set references.** A gateway of an earlier release gets the reference with an empty value: its connector logs in with an empty credential. The target refuses it unless it accepts an empty password or key, which gives no more than anonymous access. Set references only after every instance of the pool runs this release.
- **Migrations.** `00420` adds `secret_store`; `00421` adds `credential.ref` and lets a credential hold a reference instead of a sealed value. They run at server start as usual.
- **Network.** Gateways connect to the store addresses; a store with the `jwt` login fetches `<WERBOT_PUBLIC_URL>/oauth/keys` ([gateway.md](gateway.md#firewall)). The gateway reads no `VAULT_*`, `BAO_*` or proxy variable for the store.
- **Dependency.** `github.com/openbao/openbao/api/v2` v2.7.1 (MPL-2.0). No new environment variable.

### Audit export

This release adds audit export to SIEMs ([audit-export.md](audit-export.md)). Check these changes before you upgrade:

- **Migrations.** `00400` moves `audit_event` into monthly tables and copies the beta rows; `00401` adds `query_event`, `00402` adds `audit_sink` and `org_setting.recording_retention`. `00400` holds an `ACCESS EXCLUSIVE` lock on `audit_event` while it copies, so every audited write waits until it commits. Stop every server replica before the upgrade, as always. While `00400` runs, the database needs free disk space for a second copy of `audit_event` plus the WAL it writes.
- **Upgrade all server replicas together.** Recording chunks accepted by an older replica queue no query log ingest, so their query lines are never exported (the recording keeps them).
- **New settings.** `WERBOT_AUDIT_RETENTION` ([configuration.md](configuration.md#server-werbot-server-server-werbot-server-migrate)) and the organization setting `recording_retention`. Both keep everything by default.
- **Connections.** The new `export` queue adds 4 workers per replica; see the connection budget in [scaling.md](scaling.md#postgresql).

### SFTP and SCP

This release serves SFTP and SCP through the gateway and checks every file operation ([sftp.md](sftp.md)). Check these changes before you upgrade:

- **New action for everyone.** `ssh` resources gain the action `ssh.sftp`, and bindings and grants allow it: every user with access to an `ssh` resource can transfer files through the gateway. Restrict it with command rules, folder rules or a custom `forbid` on `ssh.sftp` before you upgrade the gateways. Agents never get it (`agent:baseline:sftp`).
- **Order.** SFTP works only when the server and every gateway run this release. Upgrade the server first, as usual ([Upgrade a cluster](#upgrade-a-cluster)): a gateway of this release on an older server refuses SFTP with `Resource <resource> does not support sftp sessions` and logs `sftp: the server's policy does not know ssh.sftp; upgrade the server`. A gateway of an earlier release has no `sftp` subsystem: clients read `subsystem request failed`. Upgrade every gateway before you rely on SFTP.
- **Custom Cedar.** The context key `sftp_op` is new. A gateway of an earlier release does not set it, so a custom policy that reads `context.sftp_op` fails to evaluate there, and the error denies every request the policy applies to. Add such policies only after every gateway is upgraded.
- **`internal:sftp` is reserved.** An exec of the literal command `internal:sftp` is now refused. Through a gateway of an earlier release it still runs, and the new server records it as a query log: its replay shows no terminal output, while the recording chunks and the hash chain are kept. Upgrade the gateways to close this.
- **No migrations and no new environment variable.** Targets need an SFTP server for the login (OpenSSH: `Subsystem sftp`).

### SSH CA for targets

This release adds certificates between the gateway and SSH targets: the `ssh_ca` credential, `host_cert_required` and `werbot host enroll` ([ssh-ca.md](ssh-ca.md)). Check these changes before you upgrade:

- **TOFU resources no longer negotiate host certificates.** A resource without `host_cert_required` now asks only for plain host keys. If its pinned key is a certificate type (`*-cert-v01@openssh.com` under Resources, Host key), the next connection fails with `SSH host key mismatch for <resource>`. Clear the host key of such a resource once (Resources, Host key, Clear); the next connection pins the plain key. There is no data migration.
- **No DSA host keys.** `golang.org/x/crypto` v0.59.0 dropped `ssh-dss` from the default host key algorithms, so a target that offers only a DSA host key no longer connects. Give it an ed25519 or ECDSA host key.
- **Migrations.** `00380` to `00382` add the organization target and host CAs, host join tokens, enrolled hosts and renewal nonces, and the `ssh_ca` credential kind. They run at server start as usual; the CAs are created on first use.
- **Gateways.** Upgrade the standalone gateways (after the server) before you create `ssh_ca` or `host_cert_required` resources: older ones cannot serve `ssh_ca` resources, and the server refuses sessions on `host_cert_required` resources through them with `gateway does not support host certificates; upgrade it`. Users of an older gateway see access denied; the server log names the cause (`tunnel: start session refused`).
- **Dependency.** `golang.org/x/crypto` v0.59.0 (and `golang.org/x/term` v0.48.0). No new environment variable.

### PostgreSQL connector

This release adds the `postgres` resource type ([databases.md](databases.md)). Check these changes before you upgrade:

- **Preset renamed.** `postgres` is now a built-in type name, so migration `00262` renames every resource preset named `postgres` to `postgres-<first 8 hex digits of its id>`. Resources keep their preset (the link is the id) and the display name does not change. Create a resource of the built-in `postgres` type for database proxying; the renamed preset keeps working as a `tcp` preset.
- **Migrations.** `00260` to `00262` add the query log recording format and the `session.queries` counter, the credential slot and the `client_cert` credential kind, and the preset rename. They run at server start as usual.
- **Gateways.** Upgrade standalone gateways after the server: older ones do not serve `postgres` resources.

### Web terminal, live view and terminate

This release adds a web terminal, a live view and Terminate ([web-terminal.md](web-terminal.md)). Check these changes before you upgrade:

- **New listener `:8444`.** Every server replica opens `WERBOT_INTERNAL_ADDR` (default `:8444`), an mTLS-only listener that replicas use to bridge browser streams. It accepts only client certificates of the internal CA. Keep it on the private network and open it between the replicas. With several replicas set `WERBOT_INTERNAL_ADDR` and `WERBOT_INTERNAL_URL` (an address the other replicas can reach); with one replica no setting is needed ([scaling.md](scaling.md#internal-listener)).
- **Load balancer.** The balancer in front of the server or `werbot-server web` must pass WebSocket upgrades and keep idle connections at least 60 seconds ([scaling.md](scaling.md#websocket-streams)). Without it the web terminal and the live view do not connect; nothing else is affected.
- **UI origin.** The server accepts a WebSocket only from the origin of `WERBOT_WEB_URL` (it defaults to `WERBOT_PUBLIC_URL`). Set `WERBOT_WEB_URL` to the address users open in the browser ([web.md](web.md#websocket)).
- **Gateways.** Upgrade standalone gateways after the server: older ones do not serve browser streams.
- **Migrations.** `00180` to `00182` add the server replica registry, stream tickets, and the session columns for the entry (`front`) and terminate requests. They run at server start as usual.
- **Dependency.** The server includes `github.com/coder/websocket` v1.8.15; the UI includes `@xterm/xterm` and `@xterm/addon-fit`.

### AI agents

This release adds AI agents ([agents.md](agents.md)). Check these changes before you upgrade:

- **Stricter command classes, for everyone.** Forms of programs that used to be `read` but write files or run programs now get a stricter class ([policies.md](policies.md#stricter-classes)):
  - `awk` is `opaque` when its program calls `system` or `getline`, contains `@` (gawk directives such as `@include` or `@load`), has `|` or `>` after `print` or `printf`, comes from `-f` or is not literal, or when an option other than `-F`/`-v` (`--field-separator`/`--assign`) is given.
  - `sed` is `opaque` with an `e`, `w` or `W` command or an `e` or `w` flag of `s`, with `-f`, with a script that does not parse and without a script.
  - `less -o`/`-O`/`--log-file`; `curl -o`/`-O`/`--output`/`--remote-name`/`--remote-name-all`/`-D`/`-c`/`--trace`/`--trace-ascii`/`--stderr`/`--libcurl`/`--etag-save`/`--hsts`/`--alt-svc`; `wget -O`/`-o`/`-a`/`-P` and their long forms are `write`. A bare `wget <url>` is `write`; it stays `read` only with `-O -`, `-O /dev/null` or `--spider`. The values `-` and `/dev/null` stay `read`.
  - `git diff`, `git log` and `git show` with `--ext-diff` or `--textconv` are `opaque`.
  - `less` with options the classifier does not parse or a non-literal first argument is `opaque`.

  Rules on `write` or `opaque` and the **Only allowed commands** preset therefore deny these forms or ask approval for them, where they ran as `read` before. Expect more refusals and approval requests for people under such rules; give a trusted script a [class override](policies.md#class-overrides) if needed.
- **Custom `permit` policies apply to agents.** A `permit (principal, …)` without a principal type now also matches AI agents and can widen what they may do. Review your custom policies and write `principal is Werbot::User` where a policy is meant for people only ([policies.md](policies.md#custom-cedar)).
- **`Approved` line.** After an approved command approval the gateway writes `Approved` on stderr (or the terminal) before the command runs. Scripts that read the stderr of a waiting exec see this extra line.
- **No exit status for a session the gateway ends.** A command or terminal that a lock, a revoke, a cancel, the idle timeout, the max duration or a gateway shutdown ends now closes without an exit status (OpenSSH exits with 255) instead of exit 0, for people too. Scripts that read such a cut-short command as a success now see a failure.
- **Locks on agents.** The lock targets `agent`, `agent_run`, `agents_of_user` and `all_agents` are now accepted ([jit.md](jit.md#locks)).
- **Migrations.** `00160` to `00164` add the agent tables, link sessions and approvals to agent runs and add agent profiles (`cli_session.agent_id`). They run at server start as usual.
- **New dependency.** The CLI includes the MCP Go SDK (`github.com/modelcontextprotocol/go-sdk` v1.8.0) for `werbot mcp`, with its modules `google/jsonschema-go`, `segmentio/asm`, `segmentio/encoding`, `yosida95/uritemplate/v3` and `golang.org/x/time`. No new environment variable.

### Key stores and WORM recordings

This release lets CA keys and the OAuth signing key live in Enterprise key stores ([ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store)) and keeps object versions of recordings for Enterprise WORM storage ([scaling.md](scaling.md#session-recordings)). Check these changes before you upgrade:

- **Migrations.** `00680` moves each organization's user CA from `org_ssh_ca` into `org_ca` (purpose `user`) with the same key, so `werbot` certificates and gateways keep working; the user CA now rotates in Organization, Security, SSH CAs. `00681` adds rotation and key store columns to the OAuth signing key and a sealed `CryptoKey` that the server fills at start from the current key, so authorization codes survive later rotations. `00682` adds object versions and `retain_until` to recordings. They run at server start as usual.
- **User CA rotation.** Gateways get both user CA keys in their snapshot while the user CA rotates.
- **First organization.** Only owners of the installation's first organization see and rotate the OAuth signing key. While that key, current or next, is in a key store of the organization, the organization cannot be deleted. Only these owners upload or delete the Enterprise license: `SetLicense` and `DeleteLicense` refuse other owners with `only owners of the first organization manage the installation: permission denied`, the error the OAuth key refusal now shares. Owners of other organizations still read the license; `GetLicense` answers `can_manage` false for them.
- **Schema rollback.** Restoring the backup stays the way back ([Downgrade](#downgrade)). Rolling the migrations back by hand is refused while a CA key or the OAuth key is in a key store (`org_ca: keys are in a key store; rotate them back to built-in keys before downgrade`, the same for `oauth_signing_key`), while the user CA rotates (`org_ca: finish the user CA rotation before downgrade`) and while the OAuth key rotates (`oauth_signing_key: finish the OAuth key rotation before downgrade`). Rolling back `00681` drops the sealed `CryptoKey`: after a finished OAuth rotation the older server derives a different one, so authorization codes issued in the minutes before the rollback fail and those logins start again.
- **Back to Community.** Removing the Enterprise build keeps S3 Object Lock retentions and legal holds on the objects in the bucket: the storage still refuses to delete them, and `recording.retention` keeps such recordings and retries them. The legal holds and hold windows in the database are Enterprise data: Community does not see them, so `audit.retention` drops audit months under a hold once they pass `WERBOT_AUDIT_RETENTION`.
- **No new environment variable** and no new dependency in the server.

### Access reviews, compliance reports and policy simulation

This release adds the services that Enterprise access reviews, compliance reports and policy simulation use ([enterprise.md](enterprise.md#access-management-services)). Check these changes before you upgrade:

- **Migration.** `00700` adds two indexes for decision history: `audit_event_session_deny_idx` (session denials) and `query_event_org_created_idx` (query events by organization and time), on the partitioned parents (`migrations/00700_decision_history_idx.sql`). It runs at server start as usual. While it builds the indexes, writes of audit events and query events wait. On an installation with a long audit history, plan the upgrade for a quiet hour. Rolling it back drops the two indexes.
- **Reason `inactive`.** Members disabled by a compliance report schedule show `Disabled by inactive` on the members page ([enterprise.md](enterprise.md#access-management-services)).
- **Enterprise modules.** `reviews` and `reports` create their own tables at server start, with their own version tables (`goose_db_version_ee_reviews`, `goose_db_version_ee_reports`). Community ignores them.
- **No new environment variable** and no new dependency in the server.

### Identity providers: owners only

Only owners create, change and delete OIDC identity providers ([sso.md](sso.md)). Through an identity provider it sets up, an admin could sign in as an owner. Check this change before you upgrade:

- **Admins read only.** An admin still lists the identity providers on **Settings, Single sign-on** and opens each one read-only, claim mapping included; the page hides the create, edit, claim mapping and delete actions. `IdentityProviderService` `CreateIdentityProvider`, `UpdateIdentityProvider` and `DeleteIdentityProvider` refuse an admin with `permission_denied`.
- **Scripts and automation.** A script that changes identity providers with an admin's session or token must use an owner's.
- **No migration**, no new environment variable and no new dependency in the server.

### Web applications and local ports

The release adds the `site` resource type (web applications at `https://<slug>.<apps domain>`, [apps.md](apps.md)) with [application presets](apps-presets.md), the command class `admin` and the agent tool `http_request`, and changes `werbot connect`. Check these before you upgrade:

- **Upgrade the server first.** A gateway that is newer than its server asks the server for the apps certificate and gets `Unimplemented`: its `https` front (`WERBOT_GATEWAY_HTTPS_ADDR`) then runs without a certificate, accepts no TLS handshake and logs one line for each change of state. It starts serving after the server is upgraded, within a minute; nothing else on the gateway is affected. A gateway newer than the server stays unsupported ([Gateways](#gateways)).
- **Migrations.** The server applies `01000` to `01003`, `01020`, `01040` and `01041` at start. They apply also when a migration with a higher number is already in the database (migrations run out of order), so no manual step is needed. They add the apps domain of a pool, app sessions and login codes, the session kinds `http` and front `https`, the credential kinds `basic` and `cookie`, a unique subdomain per pool (`01003`; it cannot fail on an existing database, since resource names are already unique), the OIDC clients of applications (`01040`), and the SAML signing key of an organization (`01041`). After later migrations `goose down` below `01000` does nothing; downgrade by restoring the backup ([Downgrade](#downgrade)).
- **Class `admin`: servers, then gateways, then rules.** Migration `01020` lets command rules and class overrides name the new class `admin`. A gateway of an earlier release does not know the class and refuses the whole policy snapshot of an organization that uses it in a class override, so it keeps deciding by its last snapshot. A server of an earlier release closes the connection of a gateway that reports the class. Upgrade the servers, then every gateway, and only then save a rule or an override with `admin`.
- **`http_request` and the client.** Over `/mcp` the tool comes with the upgraded server. Over stdio it is part of the `werbot` client: upgrade the client on each machine that runs `werbot mcp`.
- **Agents reach sites.** An agent whose sponsor may open a `site` sends `read` requests to it without a rule of its own. Lock the agents out with a command rule on `read` or a custom `forbid` where you do not want that ([apps-presets.md](apps-presets.md#agents)).
- **Existing rules cover sites.** A command rule on labels applies to a `site` that carries them, by the class of each request: a rule that asks for an approval of `write` also holds the `POST` requests of an application.
- **Reserved preset names.** A new resource preset cannot take the name of a built-in application preset (`grafana`, `gitea`, …). An existing one keeps its name and still works; the two are different entries in the type list.
- **Sign in with Werbot.** A `site` can sign its people in through Werbot as an OpenID Connect provider ([idp.md](idp.md)). It is off until an owner or admin creates a client on the resource. The discovery document now also lists the client authentication `client_secret_post`; `werbot` and MCP clients work as before. The authorization server ignores request parameters whose names are not in lower case.
- **`/oauth/token` takes only `POST`.** So do `/oauth/revoke`, `/oauth/introspect` and `/oauth/device_authorization`. Any other method gets `405` with `Allow: POST`, for every client: a `GET` would put secrets into the address. All answers of `/oauth/token` carry `Cache-Control: no-store`. The `werbot` client uses `POST`; check scripts of your own.
- **Logs of a proxy.** When a proxy in front of the server logs full URLs, turn off the query for `/oauth/authorize/callback` and `/apps/<id>/open` before you use this sign-in. In front of the gateways do the same for `/.werbot/login`, `/.werbot/callback` and the redirect addresses of the applications ([idp.md](idp.md#what-the-application-must-do-itself)).
- **Cloud consoles.** The resource types `gcp_console` and `azure_portal` sign people in to the Google Cloud console and the Azure portal ([idp-consoles.md](idp-consoles.md)). They use no gateway. Create them after every server replica is upgraded. An old replica that creates the first pool of the organization puts existing consoles into it, and this pool can then not be deleted (`gateway still serves resources`). Open each console resource on an upgraded server and save it once: that takes it out of the pool.
- **Path `/saml/`.** The cloud consoles use `/saml/` on `WERBOT_PUBLIC_URL`. A proxy in front of the server that passes only known paths has to pass this one too.
- **New dependencies.** The server includes `github.com/russellhaering/goxmldsig` v1.6.1 and `github.com/beevik/etree` v1.8.1 for SAML signatures, with `github.com/jonboulle/clockwork` v0.5.0. No new environment variable for them.
- **Nothing changes for existing resources and the default pools.** The `https` front is off until `WERBOT_GATEWAY_HTTPS_ADDR` is set and a pool has an apps domain.
- **`werbot connect` on Linux.** A TCP port now closes a connection from a process of another user, so a client started with `sudo` or by another account (for example `sudo psql -h 127.0.0.1`) is refused: run the client as the user that runs `werbot connect`. Other systems are not affected ([security.md](security.md#local-port)).

### Stricter approvals, logins and agent runs

This release is stricter about approvals for agents, new logins and denied agents. Check these changes before you upgrade:

- **Sponsors of agents.** A sponsor no longer approves or denies the requests of their own agent when another member could approve them. This holds for requests that wait during the upgrade too. In an organization with one owner and no other approver nothing changes: the owner goes on deciding for their agents. A plan or a request by labels whose resources have different approvers is refused with `no one can approve this request` when only the sponsor covers all of them. `four_eyes` stays a complete ban ([jit.md](jit.md#sponsors-of-agents)).
- **Reserved logins.** New users cannot get the logins `admin`, `administrator` and `root`. Setup and the invitation answer `login "admin" is reserved, choose another`; an identity provider or SCIM gives `admin-2`. Users who have such a login keep it, and a login cannot be changed. An application with [header sign-in](apps-presets.md#header-sign-in) receives it, so look for these users first (the first query below).
- **Pause of an agent run.** Denials now add up over all sessions of a run; before, every new session set the count back to 0. A run that gets refusals on databases or through MCP can therefore pause sooner, at the fifth one. An allowed SSH command, **Resume** or more than 10 minutes without a denial starts the count again ([agents.md](agents.md#pause-after-denials)).

The web applications and cloud consoles are new in this release. If you already ran them from an earlier build, these points change for you; otherwise know them before you start:

- **Grafana Live.** Its WebSocket is `write`, like every other. Agents open it only when a rule gives them `write`. People lose it only where a rule on `write` refuses it or asks for an approval. The gateway decides the class, so the change comes with each upgraded gateway ([apps-presets.md](apps-presets.md#websocket-messages-are-not-checked)).
- **Azure consoles and verified emails.** An Azure console, and any console with the NameID format **Email address**, opens only for a person with a verified email. The upgrade verifies nobody. The owner from the first setup, and everybody who has neither reset the password by mail nor signed in through a provider that vouches since v1.2.0, may be unverified (the second query below). What each of them has to do, also without SMTP: [idp-consoles.md](idp-consoles.md#consoles-that-need-a-verified-email).
- **Second factor for consoles.** Creating a console and changing its settings need a fresh second factor, as OIDC clients do. A script gets `mfa required` ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).
- **Images and fonts under a masking rule** (Enterprise) are shown; they were refused. The filter does not look inside them, so a scan, a chart or the metadata of an image can show personal data ([gateway.md](gateway.md#output-filters)).
- **Renewed cookies.** When an application renews a cookie of a `cookie` credential, people see `[masked]` as its value, as agents do. A page whose script reads this cookie can stop working ([apps.md](apps.md#credentials)).

Both queries only read:

```sql
SELECT login, email FROM users WHERE login IN ('admin', 'administrator', 'root');
SELECT login, email FROM users WHERE email_verified_at IS NULL;
```

## Backup

Back up before every upgrade. For the Docker Compose quick start, run in its directory (`werbot/`, with `docker-compose.yaml`):

```sh
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
docker run --rm -v werbot_werbot-data:/data -v "$PWD":/backup busybox \
  tar -czf /backup/werbot-data-$(date +%F).tar.gz -C /data .
```

The cluster example (`docker-compose.cluster.yaml`, run in its directory) keeps recordings in S3 (SeaweedFS), so back up Postgres only:

```sh
docker compose -f docker-compose.cluster.yaml exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
```

Store `WERBOT_SECRET_KEY` separately: without it the backup cannot be decrypted.

## Upgrade with Docker Compose

1. Read the release notes.
2. Make a [backup](#backup).
3. Set the new tag in `.env`: `WERBOT_VERSION=v1.2.0`.
4. Run:

```sh
docker compose pull && docker compose up -d --wait
```

With one container, `up -d` is a full stop: the old container stops before the new one starts.

## Upgrade from the beta

The last `0.x` release (the public beta) upgrades to `1.x` in place, with all its data. For the Docker Compose quick start, run in its directory:

```sh
docker compose stop werbot
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
docker run --rm -v werbot_werbot-data:/data -v "$PWD":/backup busybox \
  tar -czf /backup/werbot-data-$(date +%F).tar.gz -C /data .
# set WERBOT_VERSION=v1.2.0 in .env
docker compose pull && docker compose up -d --wait
```

1. Stop the server and `werbot-server web`, then make the [backup](#backup) of the database and the data volume (recordings) while only Postgres runs.
2. Set the new `WERBOT_VERSION` and start. From `v1.1.0` on, take `docker-compose.yaml` of the new tag first: the beta file runs `/werbot healthcheck`, which the new image no longer serves ([1.0 → 1.1](#10--11-client-and-server-binaries)). The server applies the migrations of every release since the beta at start; read the [release notes](#release-notes) for what they change.
3. Standalone gateways of the beta keep running and reconnect to the new server (N-1). They serve what they served before; the new resource types and features of the release notes need upgraded gateways.
4. Upgrade the gateways one instance at a time (see [Gateways](#gateways)).

Old passwords, recordings, audit events and credentials stay valid; every existing credential becomes the `primary` credential of its resource.

## Upgrade a cluster

Use this order for a setup with several server replicas, `werbot-server web` and standalone gateways:

1. Stop every server replica and `werbot-server web`. Replicas of different versions do not run together. Gateways keep running; they cannot open new sessions until a server is back.
2. Make a [backup](#backup).
3. Start the new server version. One replica applies migrations under an advisory lock; the others wait.
4. Start `werbot-server web` of the same version. A different version makes the UI show a version-mismatch banner.
5. Upgrade the gateways one instance at a time: stop the instance, start the new version, and wait until it shows online under Gateways before the next one. Sessions on the stopped instance end, so plan a window per instance.

For the example in `deploy/`, stop the server and web only (a plain `stop` with the `gateways` profile would stop the gateways and Postgres too, and the backup would fail):

```sh
docker compose -f docker-compose.cluster.yaml stop web server
docker compose -f docker-compose.cluster.yaml exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
# set WERBOT_VERSION in .env
docker compose -f docker-compose.cluster.yaml pull server web
docker compose -f docker-compose.cluster.yaml up -d --wait
docker compose -f docker-compose.cluster.yaml --profile gateways up -d --no-deps gateway-1
# gateway-1 online under Gateways, then:
docker compose -f docker-compose.cluster.yaml --profile gateways up -d --no-deps gateway-2
```

Stop the servers first: `up -d` recreates containers one by one, so the old and the new server version would run together.

## Upgrade the binary

Replace the `werbot-server` file and restart the process. Replace `werbot` on client machines. Verify the download first: [security.md](security.md#verifying-releases).

## Migrations

`werbot-server server` applies migrations (schema and River job queue) at start, under an advisory lock, so replicas do not race. To run them by hand: `werbot-server migrate`.

## Downgrade

Not supported: an older server is not built for the newer schema. It may start on it and then fail or damage data. Restore the backup made before the upgrade instead:

1. Stop the server, `werbot-server web` and every gateway upgraded since, so that only Postgres runs.
2. Check that the backup reads, and keep a dump of the current database in case the restore goes wrong.
3. Re-create the database (the newer release added tables that block a plain `pg_restore --clean`) and restore into it.
4. Set the previous `WERBOT_VERSION` and start. When you go back to 1.0, restore the 1.0 compose files too: their healthcheck uses `/werbot`.

```sh
docker compose stop werbot
# each step runs only if the one before it succeeded
docker compose exec -T postgres pg_restore --list < werbot-2026-11-18.dump > /dev/null &&
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-before-downgrade-$(date +%F).dump &&
docker compose exec -T postgres dropdb -U werbot --force werbot &&
docker compose exec -T postgres createdb -U werbot werbot &&
docker compose exec -T postgres pg_restore -U werbot -d werbot < werbot-2026-11-18.dump
# set the previous WERBOT_VERSION in .env
docker compose up -d --wait
```

Everything written after the backup is lost. Start the gateways with the previous version too: a gateway newer than the server is not supported.

## Gateways

A gateway runs the server's version or the previous minor release ([Version skew](api-stability.md#version-skew)); a gateway newer than the server is not supported. Upgrade the servers first, then the gateways one instance at a time (see [Upgrade a cluster](#upgrade-a-cluster)). An instance keeps its identity and pool host key in its data directory, so a new version needs no new join token. A standalone gateway offline for more than 24h needs a new join token ([configuration.md](configuration.md#gateway-werbot-server-gateway)).

## Web

`werbot-server web` runs the same version as the server and is upgraded with it (see [Upgrade a cluster](#upgrade-a-cluster)).
