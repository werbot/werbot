# Upgrading

## Versioning (1.x)

Werbot follows semantic versioning from `v1.0.0`:

- A `1.x` release keeps the public API compatible. An incompatible change of `werbot.v1` comes only in a new package `werbot.v2`, after the old part was deprecated for two minor releases ([api-stability.md](api-stability.md)).
- The server applies its database migrations at start ([Migrations](#migrations)); there is no manual step.
- A gateway runs the server's version N or one of the two previous minor releases, N-1 or N-2 ([Version skew](api-stability.md#version-skew), [Gateway versions](gateway.md#versions)). Upgrade the servers first, then the gateways one instance at a time, each to the version of the servers. A gateway older than N-2 goes first, to the version the servers run now: [1.2 → 1.3](#12--13-ssh-relay-gateway-versions-and-packages).
- Security fixes go to the current and the previous minor release. `0.x` releases are not supported ([security.md](security.md#supported-versions)).

## Release notes

### Menu and addresses of the web UI

The menu of the web UI has new sections. **Activity**, **Resources**, **Policies**, **People** and **Settings** replace **Access** and **Organization**. **Dashboard**, **Instance** and **Profile** stay.

Four pages have new names: **Folders** is now **Folder rules**, **Terminal** is **Terminal rules**, **Custom Cedar** is **Cedar policies** and **Settings** is **General**.

The address of a page now begins with the address of its section, and pages below it move with it. Old addresses do not redirect, so bookmarks and links in mails and chats sent before the upgrade open "not found". Permissions did not change.

| Page | Place before | Place now | Address before | Address now |
|---|---|---|---|---|
| Sessions | Access | Activity | `/sessions` | `/activity/sessions` |
| Requests | Access | Activity | `/requests` | `/activity/requests` |
| AI agents | Access | Activity | `/agents` | `/activity/agents` |
| Moderation (Enterprise) | Access | Activity | `/ee/moderation` | `/activity/moderation` |
| Locks | Access | Activity | `/locks` | `/activity/locks` |
| Audit log | Organization | Activity | `/audit` | `/activity/audit` |
| Access reviews (Enterprise) | Access | Activity | `/ee/reviews` | `/activity/reviews` |
| Compliance reports (Enterprise) | Organization | Activity | `/ee/reports` | `/activity/reports` |
| Resources | Access | Resources | `/resources` | same |
| Presets | Access | Resources | `/resources/presets` | same |
| Gateways | Access | Resources | `/gateways` | `/resources/gateways` |
| Hosts | Access | Resources | `/hosts` | `/resources/hosts` |
| Secret stores | Organization | Resources | `/settings/secret-stores` | `/resources/secret-stores` |
| SSH CAs | Organization | Resources | `/settings/ca` | `/resources/ca` |
| Password rotation (Enterprise) | Organization | Resources | `/settings/rotation` | `/resources/rotation` |
| Dynamic database users (Enterprise) | Organization | Resources | `/settings/dynamic-users` | `/resources/dynamic-users` |
| Approval policies | Access | Policies | `/policies/approvals` | same |
| MFA rules | Access | Policies | `/policies/mfa` | same |
| Approval chains (Enterprise) | Access | Policies | `/policies/approval-chains` | same |
| Ticket rules (Enterprise) | Access | Policies | `/policies/tickets` | same |
| Command rules | Access | Policies | `/policies/commands` | same |
| Folder rules | Access | Policies | `/policies/paths` | same |
| Terminal rules | Access | Policies | `/policies/terminal` | same |
| Moderation rules (Enterprise) | Access | Policies | `/policies/moderation` | same |
| PII masking (Enterprise) | Access | Policies | `/policies/pii` | same |
| Cedar policies | Access | Policies | `/policies/custom` | same |
| Policy simulation (Enterprise) | Access | Policies | `/policies/simulate` | same |
| Members | Organization | People | `/members` | `/people/members` |
| Teams | Organization | People | `/teams` | `/people/teams` |
| Single sign-on | Organization | People | `/settings/sso` | `/people/sso` |
| SAML (Enterprise) | Organization | People, Single sign-on, tab SAML | `/settings/sso/saml` | `/people/sso/saml` |
| LDAP (Enterprise) | Organization | People, Single sign-on, tab LDAP | `/settings/sso/ldap` | `/people/sso/ldap` |
| Email domains | Organization | People | `/settings/domains` | `/people/domains` |
| SCIM provisioning (Enterprise) | Organization | People | `/settings/scim` | `/people/scim` |
| Shared Signals (Enterprise) | Organization | People | `/settings/ssf` | `/people/ssf` |
| General | Organization | Settings | `/settings` | same |
| Usage | Organization | Settings | `/settings/usage` | same |
| Support access | Organization | Settings | `/settings/support-access` | same |
| Billing (Enterprise) | Organization | Settings | `/settings/billing` | same |
| MSP (Enterprise) | Organization | Settings | `/ee/msp` | `/settings/msp` |
| Chat integrations (Enterprise) | Organization | Settings | `/settings/integrations` | same |
| On-call (Enterprise) | Organization | Settings | `/settings/oncall` | same |
| Ticket systems (Enterprise) | Organization | Settings | `/settings/itsm` | same |
| AI assistant (Enterprise) | Organization | Settings | `/ee/ai` | `/settings/ai` |
| Audit export | Organization | Settings | `/settings/audit-export` | same |
| Organization data | Organization | Settings | `/settings/organization` | same |
| Recording retention (Enterprise) | Organization | Settings | `/settings/retention` | same |
| Key stores (Enterprise) | Organization | Settings | `/settings/key-stores` | same |
| License (Enterprise) | Instance | Instance | `/settings/license` | `/instance/license` |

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
- **OAuth key and license.** The OAuth signing key and the Enterprise license belong to the installation. Since [Several organizations](#several-organizations-and-sign-in) only instance admins manage them; that note lists who becomes one. While the OAuth key, current or next, is in a key store of an organization, that organization cannot be deleted.
- **Schema rollback.** Restoring the backup stays the way back ([Downgrade](#downgrade)). Rolling the migrations back by hand is refused while a CA key or the OAuth key is in a key store (`org_ca: keys are in a key store; rotate them back to built-in keys before downgrade`, the same for `oauth_signing_key`), while the user CA rotates (`org_ca: finish the user CA rotation before downgrade`) and while the OAuth key rotates (`oauth_signing_key: finish the OAuth key rotation before downgrade`). Rolling back `00681` drops the sealed `CryptoKey`: after a finished OAuth rotation the older server derives a different one, so authorization codes issued in the minutes before the rollback fail and those logins start again.
- **Back to Community.** Removing the Enterprise build keeps S3 Object Lock retentions and legal holds on the objects in the bucket: the storage still refuses to delete them, and `recording.retention` keeps such recordings and retries them. The legal holds in the database stay in force: audit retention keeps their windows, recording retention keeps every recording of an organization with an active hold, and the deletion of such an organization and its purge are refused ([organizations.md](organizations.md#legal-holds-after-a-move-back-to-community)).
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

### Database roles and row-level security

This release keeps the rows of each organization apart in PostgreSQL with row-level security, in every edition ([database-roles.md](database-roles.md)). Check these changes before you upgrade:

- **PostgreSQL 18.7.** The new server does not start on an older one, also not on 18.0 to 18.6: `PostgreSQL 18.6 is too old: Werbot needs 18.7 or newer (CVE-2026-120154)`. It changes nothing in the database before that check. Look at the version with `SHOW server_version;` and update your own or a managed PostgreSQL to the newest 18.x first. With the compose files `docker compose pull` does it, as in the steps below ([Upgrade with Docker Compose](#upgrade-with-docker-compose)).
- **Database roles.** The first start creates the roles `werbot_owner`, `werbot_app` and `werbot_system` when the login of `WERBOT_DATABASE_URL` may create roles. The compose files in `deploy/` log in as the PostgreSQL superuser, so they need nothing more. Otherwise print the SQL with the new binary before the upgrade, `werbot-server migrate --print-roles-sql` (Enterprise: `werbot-server-ee migrate --print-roles-sql`), and have a database administrator run it once ([Without CREATEROLE](database-roles.md#without-createrole)). Without the roles the new server does not start: `database roles missing: run "werbot-server migrate --print-roles-sql"`.
- **Stop every server replica.** At its first start the new server gives every object the login owns in schema `public` to `werbot_owner`. From then on the login holds no table privilege of its own. A replica of an earlier release does not switch roles: with a login that is not a superuser it fails on its queries. Stop every replica before you start the new version, as always ([Upgrade a cluster](#upgrade-a-cluster)).
- **Migrations.** `00760` grants the roles their rights and adds the functions that put row-level security on a table. `00761` turns it on for every table and partition except the installation tables (the table in [Policies](database-roles.md#policies)), existing data included; it changes no rows. In Enterprise, each module's migration `00002_rls` (`00003_rls` for `links`, `pagerduty` and `worm`) does the same for the module's `ee_*` tables at the same start, and `worm` gives each `ee_legal_hold_session` row the organization of its hold. `00762` adds the organization to `notify.channel` jobs that are not finished yet. They run at server start as usual. A row without an organization (`org_id` is `NULL`), such as an installation audit event, is visible only to installation work.
- **Queued jobs.** A job of an organization now names it in its arguments (`org_id`). `audit.export`, `querylog.ingest` and `recording.lock` jobs carry it already, and `00762` adds it to queued `notify.channel` jobs. Any other queued job of an organization without it is cancelled with `tenancy: job without org`; the server logs `job without org` with the job's `kind` and `id`. In Enterprise, queued `worm.hold_apply`, `worm.hold_release` and `itsm.sync` jobs get `org_id` from their hold or ticket; a hold job whose hold is gone is cancelled the same way, and an `itsm.sync` job whose ticket is gone is logged and changes nothing. Check the log after the first start.
- **Backups.** The backup commands below run `pg_dump` as the compose superuser and keep working. From the first start on, the login of `WERBOT_DATABASE_URL` holds no table privilege of its own: a backup that reads the tables as that login, when it is not a superuser, gets `permission denied`. Run `pg_dump` as a superuser, as the commands below do, and check a backup made with any other role by restoring it.
- **Downgrade.** Restore the backup made before the upgrade, as always ([Downgrade](#downgrade)). The roles stay in the PostgreSQL cluster; an earlier release does not use them.
- **No new environment variable** and no new dependency in the server. Gateways and `werbot-server web` do not connect to the database and need no change.

### Several organizations and sign-in

This release lets one installation hold several organizations, with instance admins, verified email domains, an email-first login and switching between organizations ([organizations.md](organizations.md)). With one organization little changes. Check these changes before you upgrade:

- **Instance admins.** The license, the OAuth signing key, the installation settings and new organizations belong to [instance admins](organizations.md#instance-admins). The upgrade makes every enabled owner an instance admin when the installation has exactly one organization. With several organizations nobody gets the flag: set it [with SQL](organizations.md#make-a-user-an-instance-admin) after the upgrade. Owners promoted later get no flag. Nobody has to sign in again.
- **License.** The license page moves to **Instance, License**. `LicenseService` refuses everybody but instance admins with `instance admin required`, `GetFeatures` gives the expiry, the limits and the usage only to them, and the license emails go to them (to the owners only while no instance admin can sign in).
- **Login page.** The page asks for the email first, then offers the password and the IdPs ([Web UI](organizations.md#web-ui)). With one organization the IdP buttons appear after the email step, no longer on the first page. The page calls `StartLogin` before each login, in the same `login:ip:<ip>` limit. With several organizations an LDAP provider's form opens after the email step only for an address of its organization's verified domain.
- **Cross-origin requests.** The server and `werbot-server web` refuse with `403` every changing request that a browser sends from another origin ([security.md](security.md#cross-origin-requests)). With a separate web UI set `WERBOT_WEB_URL` to the address users open, and keep the `Host` header in a proxy in front of web; otherwise every change in the UI fails over plain `http://`. A cross-origin `POST /oauth/authorize` gets `403`; clients open it with `GET`.
- **OIDC issuer.** The callback refuses an answer whose `iss` differs from the issuer, or lacks it while the IdP advertises it ([sso.md](sso.md#issuer-check)). In Keycloak turn **Exclude Issuer From Authentication Response** off before the upgrade, or its users cannot sign in.
- **SCIM answers `409` more often.** `Identity.Provision` (Enterprise SCIM) links an existing account only when the organization may take it over. It refuses: an instance admin without a membership, unless the organization verified the domain; a user outside the organization with a password and an address never proved, also with one organization (accounts from before such proofs existed have none until a password reset); a former member with a password whose address only the organization's own IdP vouched for, while the organization has not verified the domain; and an account without a password and without a proved address that belongs to another organization, also when the organization verified the domain ([sso.md](sso.md#provisioning-and-linking)). A password reset proves the address. The account without a password joins only by an invitation; for an address it holds, an instance admin deletes the account and the organization provisions the person again.
- **New pages for instance admins.** With one organization the instance admins (after the upgrade, every enabled owner) also see the **Instance** section, **Create organization** in the profile menu, **Organization, Security, Email domains** and the **Require single sign-on** card on **Settings, Single sign-on** ([Web UI](organizations.md#web-ui)). Nothing changes until one of them is used.
- **On-call email match.** With several organizations only an IdP of the organization that verified the domain of an address proves it; proofs set before stay. In an organization without that domain, Enterprise on-call (PagerDuty) does not find such a member by email: link the PagerDuty account, reset the password or verify the domain.
- **New email by link.** A new email on Profile takes effect only through a link mailed to the new address (1 hour), and following it signs the account out everywhere ([security.md](security.md#email-and-password-changes)). Without SMTP (`WERBOT_SMTP_HOST` empty) a new email is refused.
- **More ends with a revoke.** A password reset or change, a new email and a revoke of a member's sessions (IdP recheck, SCIM, Shared Signals, the 90-day rule) also end approved CLI and device logins that have not fetched their tokens, and logins waiting for the second factor. A new email also ends CLI sessions, agent profiles and their runs. An approved CLI login ends with the browser session that approved it (logout, switch). Logins approved in the 10 minutes before the upgrade belong to no session: a revoke right after the upgrade does not end them.
- **Restricted IdP sessions.** Once a second organization exists, a session that an IdP opens without a verified domain for the user's email works only in its organization ([organizations.md](organizations.md#accounts-shared-by-several-organizations)). Check the accounts, SSH keys and second factors before you create the second organization.
- **Migrations.** `00780` to `00785` add the instance admin flag and `org_creation`, `org_domain`, `sso_enforced`, the restricted flag of sessions with the organization of SSH keys added in them, the approving session of CLI logins, and email change links. They run at server start as usual. The new job `org_domain.check` runs every hour and at start. Rolling `00783` back by hand signs out restricted sessions and deletes the SSH keys bound to an organization.
- **API.** New: `InstanceService`; `OrganizationService` `CreateOrganization` and the domain methods; `AuthService` `StartLogin`, `ListMyOrganizations`, `SwitchOrganization` and `ConfirmEmailChange` (public); `pending_email` in the profile answers; CLI `werbot login --org`, `werbot org list` and `werbot org switch`. All are additions. One answer changes: `ListIdentityProviders` without a session lists providers only when the installation has one organization; the login page uses `StartLogin`. No new environment variable and no new dependency.

### 1.2 → 1.3: SSH relay, gateway versions and packages

This release adds the SSH relay, a version policy for gateways, one-command gateway installs ([gateway.md](gateway.md#relay), [gateway-install.md](gateway-install.md)) and an encryption key for each organization ([organization-data.md](organization-data.md)). Check these changes before you upgrade:

- **Stop every server, back up the database, then start 1.3; the backup is the only way back.** What 1.2 stores after the backup is not in it. The first start encrypts every stored secret of every organization again, with a key of the organization: credentials, CA keys, tokens, client secrets, pool host keys and secrets of Enterprise modules. It starts by itself and cannot be undone. Version 1.2 cannot read these secrets afterwards; to go back, restore the backup ([Downgrade](#downgrade)). The backup needs `WERBOT_SECRET_KEY` and the keys in `WERBOT_SECRET_KEY_PREVIOUS`, and from now on it holds the only copy of the new keys (table `org_key`).
- **Suspend, delete and purge organizations.** An instance admin can suspend an organization, or block it, which closes reading too; an owner or an instance admin can delete it. At least 30 days later an hourly job removes its data and destroys its key ([organizations.md](organizations.md#suspend-delete-and-restore-an-organization)). A deletion is refused while the organization has a legal hold, [also in Community after a move back](organizations.md#legal-holds-after-a-move-back-to-community), or while no other organization has an active owner.
- **Give the S3 key of the installation more rights.** It needs `s3:GetBucketObjectLockConfiguration`, also on a bucket without Object Lock: without it no organization can be deleted. The purge also lists and deletes versions and reads retentions and legal holds, and a failed export removes its unfinished upload. The full list is in [scaling.md](scaling.md#session-recordings).
- **Do not run 1.2 and 1.3 servers together.** If one still runs, it cannot open the secrets that were moved: sessions, logins and exports through it fail. Secrets it writes with the old key work on 1.3, which moves them later. A 1.2 server that takes a chunk of a recording begun by 1.3 breaks that recording for good: it stores the chunk unencrypted at the old place, and verification reports `chunk_missing`.
- **The server knows its database and its address.** The first start of 1.3 records them in the table `installation` (`00872` adds the columns), logs `installation recorded` and works; nothing has to be confirmed, also when you change the address in the same step. Once the first account exists, a later start with another database or another `WERBOT_PUBLIC_URL` waits until you [confirm the installation](failure-modes.md#confirm-the-installation). Give every replica the same `WERBOT_PUBLIC_URL` before the upgrade: one with another address waits. A backup from before the upgrade has no such record, so set `WERBOT_OUTBOUND=off` before you start 1.3 on a restored one or on a copy to try the upgrade ([steps](failure-modes.md#restore-a-snapshot-or-an-older-backup)). `00873` adds two columns that keep the [audit export](audit-export.md#after-a-move-to-another-postgresql) in order when the database moves to another PostgreSQL.
- **How to see that it is done.** The server works normally while it moves the secrets. When `SELECT resealed_key_id FROM installation` is not empty, no secret of an organization with an installation key is left. TOTP secrets, the CA key of the gateway tunnel, the signing key of recordings, the OAuth signing key, queued emails and the state of a login or connection in progress are not moved: they belong to a person or to the installation, or name their organization only once they are opened, and stay encrypted with `WERBOT_SECRET_KEY`, or with the key in `WERBOT_SECRET_KEY_PREVIOUS` that was current when they were written ([organization-data.md](organization-data.md#keys)). It takes about a second for 10,000 secrets and at least a minute until this state is written. Secrets that cannot be moved stay as they are, the log names them, and the state stays empty until they are gone or can be read ([organization-data.md](organization-data.md#secrets-of-version-12-and-older)).
- **Change `WERBOT_SECRET_KEY` on all replicas at once or in two steps.** A replica that has only the old key cannot use the secrets of organizations once another one runs with the new key; with 1.2 only values written after the change were affected ([organization-data.md](organization-data.md#change-the-installation-key)).
- **Gateways of 1.0: update them before the servers, and never past the servers.** Server 1.3 accepts gateways of 1.1, 1.2 and 1.3 and refuses every 1.0 gateway when it connects. A gateway newer than its server is not supported, so do not update a gateway to 1.3 while a server is older. An order that works from every start: with servers on 1.0, update the servers to 1.1 first, then the gateways to 1.1. With servers on 1.1 or 1.2, update the gateways to the version of the servers. Then update the servers to 1.3, and last the gateways to 1.3 one instance at a time. Gateways of 1.1 and 1.2 need no step before the servers; for them the order stays servers first.
- **If you update the servers first anyway.** A refused gateway keeps its running sessions, as with a broken tunnel, but the server cannot end them (a `strict` organization ends them after 60 s). The server marks them ended with `gateway_lost` within about 2.5 minutes and lists them as sessions that may still run. Its recordings and session ends still arrive.
- **Keeping 1.0 gateways for a while.** After the server upgrade run `UPDATE installation SET gateway_min_version = '1.0.0'` as the database superuser, for the compose files with `docker compose exec -T postgres psql -U werbot -d werbot -c "UPDATE installation SET gateway_min_version = '1.0.0'"`. Another login needs `SET ROLE werbot_system;` first; the application role only reads the table. Refused gateways connect on their next try and show as `deprecated`. Werbot does not test 1.0 gateways with 1.3. When they are updated, set the value back with `UPDATE installation SET gateway_min_version = ''`. A part of the version above 2147483647 makes the server ignore the whole setting.
- **The relay is off for existing pools.** Pools that exist at the upgrade keep `relay` off, so the upgrade opens no new way to a gateway. New pools have it on. Turn it on per pool ([gateway.md](gateway.md#relay)). Clients need `werbot` 1.3 or newer for it. If you roll back below migration `00800` and upgrade again, the relay is off for every pool.
- **Mail about old gateways.** Owners get an email at most every 7 days when a gateway seen in the last 7 days runs a version that is refused now or will be refused by the next minor release.
- **Migrations.** `00800` adds `gateway.relay` and the transport `relay` of sessions; `00801` adds `installation.gateway_min_version`. `00800` checks the table `session` once, so on a very large table the first start takes a little longer. `00820` adds the daily activity marks and fills them from the audit log of the last 30 days (about 2 s per million audit events in our test); `00821` adds the table of per-organization limits. `00860` adds an index to `session` and one to `access_grant` and deletes access bindings whose user is no longer a member of the organization or whose team no longer exists; they gave no access. Writes to both tables wait while it runs: under a second for 1,000,000 sessions on a fast disk, longer on a slow one. `00861` adds `org_key` and the state of the encryption; it cannot be rolled back while a key exists. `00863` adds the table of the exports of organizations; rolling it back deletes the list of exports and leaves their files in the storage. `00862` adds the settings of own buckets and the encryption columns of recordings. `00864` adds the state of organizations and four indexes on `session`; writes to it wait while they are built, longer on a large table. `00865` adds the report of a purge. `00866` adds `installation.setup_at`. Enterprise `reviews` `00004` and `reports` `00003` set the `search_path` of two trigger functions. They run at server start as usual. `00820` fills the marks once: actions that a 1.2 server records after it are not counted later. `00900` adds the time when a disabled member was last enabled again; members who were enabled again before the upgrade have none and count as before.
- **Queue of recordings.** `recording.lock` and `recording.retention` now run in the River queue `recordings` with 2 workers per replica, no longer in `maintenance`. Jobs that 1.2 queued in `maintenance` still run there. `recording.lock` of recordings in the own bucket of an organization runs in the new queue `recordings_own` with 4 workers. `querylog.ingest` of recordings in the own bucket of an organization runs in the new queue `querylog_own`, also with 2 workers; for all other recordings it stays in `export`. Exports of organizations run in the new queues `org_export` (1 worker) and `org_export_own` (2 workers); what they need is in [scaling.md](scaling.md#postgresql). Start exports only when every replica runs 1.3: a 1.2 server can discard an export job that has run for 10 minutes, and the export is then not made again after a failure.
- **The server writes to `WERBOT_DATA_DIR`, also with S3.** Exports of organizations need it for temporary files. The directory of the images can be written to. A server with a read-only root file system needs a volume there, in Kubernetes an `emptyDir` ([scaling.md](scaling.md#kubernetes)).
- **Recordings from before a change of the storage.** If the installation once changed from the file system to S3, the recordings made before are still listed but cannot be replayed, as in 1.2. When their retention ended, 1.2 deleted their entries and left the files; 1.3 deletes neither, because what it cannot read it does not delete, and logs `recording retention: recordings that are due stay` once a day for each organization that has such recordings due. Exports of organizations are treated the same: after such a change the older ones cannot be downloaded, their files stay, and the server logs `objects of old exports stay in their storage` every hour once they are due, until the earlier storage is set again. The purge of a deleted organization with such recordings or exports waits with the reason `former_storage` until the old storage is set again or an operator gives it up ([failure-modes.md](failure-modes.md#a-former-storage)). A change between two buckets or two directories is not tracked: copy the old objects before you make it, and do not empty the old storage while anybody needs them. What stays there of an organization that is purged later is not deleted, and `organization.purged` does not name it ([configuration.md](configuration.md#session-recordings)).
- **Agent runs.** The wait of up to 2 seconds for a free session slot works only with gateways of 1.3 or newer; older ones refuse at once, as before ([agents.md](agents.md#werbot-agent-run)).
- **Printed SSH configs.** A block of `werbot ssh-config` from 1.2 keeps working while the address of its pool stays. Print it again to use the relay ([cli.md](cli.md#openssh-config)). The new blocks need `werbot` in the `PATH` of `ssh`.
- **An active user means more.** A user was active after a login or the start of a session. Now any audited action of a member counts, an active agent is one with a started run or an audited action of a run, an agent run no longer counts its sponsor, and an instance admin who is not a member no longer counts ([usage.md](usage.md#who-is-active)). The license count can grow with no change in use, so an installation near its limit can get the over-limit email and banner. Usage over a license limit still blocks nobody.
- **Usage and plan limits.** New page **Organization, Usage** and `UsageService/GetUsage`, both for owners and admins ([usage.md](usage.md)). A self-hosted installation has no plans, so nothing is limited.
- **Requests without a session.** One IPv4 address, or one IPv6 /64, may send 1200 API requests per minute without a session, sign-ins included; more get `429` with `Retry-After` ([scaling.md](scaling.md#api-requests)). Behind a proxy or a balancer set `WERBOT_TRUSTED_PROXIES` before the upgrade ([configuration.md](configuration.md#behind-a-reverse-proxy)): without it all visitors have the address of the proxy and share the 1200 requests.
- **Bounds of custom Cedar policies.** One text, and all enabled texts of an organization together, may have at most 100 policies, 64 KiB, 5,000 Cedar tokens and 4 KiB of `like` patterns. An organization that has more keeps working: its texts stay in force and can be disabled and deleted. They cannot be enabled or changed until they fit, and when the sum is too large, that can mean disabling another text first. A `forbid` in a disabled text does not apply, so check the number and the size of your texts before you change one ([policies.md](policies.md#custom-cedar)).
- **Lists and checks with custom policies take turns.** Lists of resources, plans of agents and commands on trial in organizations with custom policies run two at a time on a server, and one for each organization. What gets no turn within 10 seconds fails with `busy, try again later`; a script can try again. Sessions do not wait for these turns.
- **500 class overrides.** An organization can add at most 500 [class overrides](policies.md#class-overrides); more are refused with `class rule limit reached (500)`. Saved ones above that stay in force.
- **More commands can be `opaque`.** A command that takes too much work to compare with the class overrides gets the classes of all overrides besides its own and is `opaque`. A command over 4 KiB, or a shorter one that is costly to compare, waits for its turn. After 10 seconds without one the gateway takes it as `opaque`, and a plan or a trial answers `too many long commands are checked, try again later`. If you have many overrides, look at what your rules say about `opaque` ([policies.md](policies.md#limits-of-the-classifier)).
- **`secret_tables`.** A database request whose table names take too much work to compare with the patterns gets the class `secrets`. An ordinary request is far below the bound ([databases.md](databases.md#requests-with-very-many-names)).
- **Blocked and detached organizations.** `00940` adds the state `blocked` ([failure-modes.md](failure-modes.md#a-blocked-organization)). It cannot be rolled back while an organization is blocked. `00941` adds the function behind `werbot-server detach-organization`, which takes an organization out from under its MSP ([msp.md](msp.md#detach-a-child)).
- **Legal holds of Werbot Enterprise.** Migration `00006` of the module `worm` adds the notes about who set the S3 legal hold of an object. Who set those on recordings that were held before 1.3 is not known: the release of such a hold leaves them on the objects, shows how many there are and gives their list ([Recording retention](https://docs.werbot.com/enterprise/worm/#legal-holds-that-stay)). Give the access key of the recordings bucket, and of the own buckets of organizations, the permission `s3:GetObjectLegalHold`; without it new holds work too, but their release leaves the S3 legal holds as well.
- **500 sessions of one user.** One user can have at most 500 sessions at a time on one gateway, those of their agents included. Each connection of a database pool or of a MongoDB client is a session. For a service account that needs more, set `WERBOT_GATEWAY_MAX_SESSIONS_PER_USER` on the gateway; `0` means no limit ([gateway.md](gateway.md#readiness-shutdown-and-limits)).
- **Memory of a gateway.** The 500 sessions are meant for 4 GiB or more. With 1 GiB set the limit to 100, with 2 GiB to 300, and set `GOMEMLIMIT` as in the table. Plan 100 MB and 600 KB for each active SSH session, at least 200 MB ([scaling.md](scaling.md#resources)).
- **Streams and remote forwards.** One user can hold 250 streams on a server replica: web terminals, live views, moderation and relayed SSH connections together ([web-terminal.md](web-terminal.md#limits)). One SSH connection carries at most 448 connections through its remote forwards (`ssh -R`) at a time; spread more over several SSH connections ([connectors.md](connectors.md#remote-forwarding-ssh--r)).
- **Connections to PostgreSQL.** Each server replica needs up to `pool_max_conns` + 6 connections: compare the sum of all replicas with `max_connections`. The compose files of 1.3 set `pool_max_conns=20`; with a file or URL of your own add it to `WERBOT_DATABASE_URL` ([scaling.md](scaling.md#postgresql)).
- **`ssh` resources in the pool `local`.** The built-in gateway checks their address as for every other type: it opens none on loopback or link-local addresses or on the host of the database. After the upgrade look for `unhealthy` resources and move them to a separate gateway with a pool of its own. The setting that turns the check off does so for every type ([configuration.md](configuration.md#embedded-gateway)).
- **Invitations and names.** An organization sends at most 500 invitations an hour, and one address gets at most 3 an hour and 6 a day ([organizations.md](organizations.md#names-and-invitations)). New names of people and organizations have no invisible characters.
- **Stop time.** The stop times of the 1.2 files left out the relay between replicas, which needs up to 13 s. The compose files of 1.3 wait 90 s (`deploy/docker-compose.yaml` and the demo, built-in gateway), 60 s (standalone gateways) and 40 s (server of the cluster example). A compose file, systemd unit or pod spec of your own needs `stop_grace_period`, `TimeoutStopSec` or `terminationGracePeriodSeconds` to match ([install.md](install.md#docker-compose), [scaling.md](scaling.md#kubernetes)).
- **Set up on the server.** `werbot-server setup` creates the first account and its organization from a shell on the server ([organizations.md](organizations.md#set-up-on-the-server)).
- **Deletion of recordings and legal holds.** `00869` adds `deleting_at` and `incomplete_at` to `recording`; with them a legal hold that is set while recordings are deleted keeps every recording it counts ([audit-export.md](audit-export.md#retention)).
- **Sessions of a gateway without a link.** A session that ended with `gateway_lost` while its gateway may still run it counts as active in the session list and in `ListSessions`, with `gateway_away`. When the gateway is back, a session that still runs is open again, with the new audit event `session.found`; a rule of your SIEM that takes `session.end` as final needs a look ([audit-export.md](audit-export.md#ocsf-classes)). `TerminateSession` answers whether the session has ended ([failure-modes.md](failure-modes.md#a-gateway-without-a-link-to-the-server)). The retention of recordings counts from the finish of a recording when that came after the end of its session ([audit-export.md](audit-export.md#retention)). `00870` adds the column for it.
- **Deleting a gateway.** **Delete instance** and **Delete pool** end the sessions first and wait up to 10 seconds for their ends and recordings ([gateway.md](gateway.md#what-a-removal-does)). Give a script that calls `DeleteGatewayInstance` or `DeleteGateway` a time limit above that. A session whose gateway did not confirm its end has the new reason `gateway_removed`; it was `gateway_lost`. `00871` adds the column `removing_at` to `gateway_instance` and an index to `session`.
- **Support access.** Instance admins can ask to work in an organization for a short time, and its owners decide ([support-access.md](support-access.md)). After the upgrade [emergency access](support-access.md#emergency-access) is `allowed` in every existing organization: an owner who does not want it turns it off. Update the gateways right after the servers, after the backup above: a gateway older than 1.3 does not know when an access ends ([limits](support-access.md#limits)). `00867` adds the requests and `00868` the setting. Rolling `00868` back by hand drops the setting, so an organization that had turned emergency access off allows it again after the next upgrade.
- **A change of role ends support access.** When an owner or admin becomes a member in one of their organizations, every support access of that person ends at once ([support-access.md](support-access.md#when-access-ends)).
- **Organizations of an MSP.** With the feature `msp` of Werbot Enterprise an organization can create organizations for its customers ([msp.md](msp.md)). A license with `msp` lets the owners and admins of every top level organization do so, whatever `org_creation` says. No existing organization becomes a child. `00920` adds the parent of an organization, the setting `msp_access` and the name of the MSP in a support request; it cannot be rolled back while an organization has a parent.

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
- **Pause of an agent run.** Denials add up over all sessions of a run. A run that gets refusals on databases or through MCP pauses at the fifth one, so check agents that often get refusals. An allowed SSH command, **Resume** or more than 10 minutes without a denial starts the count again ([agents.md](agents.md#pause-after-denials)).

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

A server on a restored dump waits until you confirm the installation, but there are copies that it does not notice, such as a restored snapshot of a managed PostgreSQL. On those it deletes files, sends mail and changes passwords like the original. Before you start a server on a restored backup or on a copy, read [A restored backup and a copy of the database](failure-modes.md#a-restored-backup-and-a-copy-of-the-database).

Back up before every upgrade. For the Docker Compose quick start, run in its directory (`werbot/`, with `docker-compose.yaml`):

```sh
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
docker run --rm -v werbot_werbot-data:/data -v "$PWD":/backup busybox \
  tar -czf /backup/werbot-data-$(date +%F).tar.gz -C /data .
```

To restore the data volume, stop the server and run in the same directory, with the date of the backup:

```sh
docker run --rm -v werbot_werbot-data:/data -v "$PWD":/backup busybox \
  tar -xzf /backup/werbot-data-2026-11-18.tar.gz -C /data
```

On a new host Compose then warns that it did not create this volume. It uses the volume all the same.

The cluster example (`docker-compose.cluster.yaml`, run in its directory) keeps recordings in S3 (SeaweedFS), so back up Postgres only:

```sh
docker compose -f docker-compose.cluster.yaml exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
```

Store `WERBOT_SECRET_KEY`, and the keys in `WERBOT_SECRET_KEY_PREVIOUS` if there are any, separately: without them the backup cannot be decrypted.

## Upgrade with Docker Compose

1. Read the release notes.
2. Make a [backup](#backup).
3. Set the new tag in `.env`: `WERBOT_VERSION=v1.3.1`.
4. Run:

```sh
docker compose pull && docker compose up -d --wait
```

With one container, `up -d` is a full stop: the old container stops before the new one starts.

Do not leave out `pull`: it also renews PostgreSQL (`postgres:18-alpine`). `up -d` alone keeps the PostgreSQL image that the host has, and on one before 18.7 the new server does not start. `docker compose pull postgres` and the same `up` repair that.

## Upgrade from the beta

The last `0.x` release (the public beta) upgrades to `1.x` in place, with all its data. For the Docker Compose quick start, run in its directory:

```sh
docker compose stop werbot
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
docker run --rm -v werbot_werbot-data:/data -v "$PWD":/backup busybox \
  tar -czf /backup/werbot-data-$(date +%F).tar.gz -C /data .
# set WERBOT_VERSION=v1.3.1 in .env (v1.2.0 first if you run standalone gateways, see step 3)
docker compose pull && docker compose up -d --wait
```

1. Stop the server and `werbot-server web`, then make the [backup](#backup) of the database and the data volume (recordings) while only Postgres runs.
2. Set the new `WERBOT_VERSION` and start. From `v1.1.0` on, take `docker-compose.yaml` of the new tag first: the beta file runs `/werbot healthcheck`, which the new image no longer serves ([1.0 → 1.1](#10--11-client-and-server-binaries)). The server applies the migrations of every release since the beta at start; read the [release notes](#release-notes) for what they change.
3. Standalone gateways of the beta keep running and reconnect to a server of 1.0, 1.1 or 1.2. A server of 1.3 or later refuses them: upgrade to 1.2 first, then the gateways (step 4), then follow [1.2 → 1.3](#12--13-ssh-relay-gateway-versions-and-packages). They serve what they served before; the new resource types and features of the release notes need upgraded gateways.
4. Upgrade the gateways one instance at a time (see [Gateways](#gateways)).

Old passwords, recordings, audit events and credentials stay valid; every existing credential becomes the `primary` credential of its resource.

## Upgrade a cluster

Use this order for a setup with several server replicas, `werbot-server web` and standalone gateways:

1. Stop every server replica and `werbot-server web`. Replicas of different versions do not run together. Gateways keep running; they cannot open new sessions until a server is back. Relayed SSH connections end when the servers stop: give the pool an SSH address if its sessions must outlive a server restart ([gateway.md](gateway.md#relay)).
2. Make a [backup](#backup).
3. Start the new server version. One replica applies migrations under an advisory lock; the others wait.
4. Start `werbot-server web` of the same version. A different version makes the UI show a version-mismatch banner.
5. Upgrade the gateways one instance at a time, each to the version of the servers: stop the instance, start the new version, and wait until it shows online under Gateways before the next one. Sessions on the stopped instance end, so plan a window per instance.

For the example in `deploy/`, stop the server and web only (a plain `stop` with the `gateways` profile would stop the gateways and Postgres too, and the backup would fail):

```sh
docker compose -f docker-compose.cluster.yaml stop web server
docker compose -f docker-compose.cluster.yaml exec -T postgres pg_dump -U werbot -Fc werbot > werbot-$(date +%F).dump
# set WERBOT_VERSION in .env
docker compose -f docker-compose.cluster.yaml pull postgres server web
docker compose -f docker-compose.cluster.yaml up -d --wait
docker compose -f docker-compose.cluster.yaml --profile gateways up -d --no-deps gateway-1
# gateway-1 online under Gateways, then:
docker compose -f docker-compose.cluster.yaml --profile gateways up -d --no-deps gateway-2
```

Stop the servers first: `up -d` recreates containers one by one, so the old and the new server version would run together.

## Upgrade the binary

Replace the `werbot-server` file and restart the process. Replace `werbot` on client machines. Verify the download first: [security.md](security.md#verifying-releases). With Enterprise replace `werbot-server-ee`; up to and including 1.3.0 its archives and the program were called `werbot-ee` ([Enterprise upgrading](https://docs.werbot.com/enterprise/upgrading/#130-or-older-to-131-the-new-program-name)).

## Migrations

`werbot-server server` applies migrations (schema and River job queue) at start, under an advisory lock, so replicas do not race. To run them by hand: `werbot-server migrate`. Both prepare the database roles first ([database-roles.md](database-roles.md#what-the-server-does-at-start)).

## Check a restored database

Two commands of `werbot-server` help a test of your backups, and a look after an upgrade or a restore. They need the environment of the server, start nothing and change nothing, so they also work before you [confirm the installation](failure-modes.md#confirm-the-installation). With Enterprise use `werbot-server-ee`: only it knows the migrations of its modules.

`werbot-server migrate --check` compares the database with the migrations of this binary: the schema, the modules and the River job queue. It does not wait for a migration that runs.

| Exit code | Meaning |
|---|---|
| 0 | Nothing is pending. It prints `schema up to date`. |
| 3 | Migrations are pending. stderr lists them: `pending migrations: core 00941, ee_cloud 00005, river 00006`. |
| 1 | An error, for example no connection or missing [database roles](database-roles.md). |

It does not compare the other way: a database that a newer version has migrated can also give 0.

`werbot-server recordings verify` reads finished recordings from the storage of the installation, the newest first, and checks their hash chain and signature.

- `--limit N`: at most this many recordings, 1 to 10000 (default 200).
- `--since 72h`: only recordings that began in this time, counted from now.
- `--json`: the result as JSON.

It leaves out, without a count, recordings without a signed end (those that still run, and those whose gateway was lost before it delivered the end) and those that the retention or the purge of an organization has begun to delete. Recordings in the own bucket of an organization are counted, not read. For an S3 bucket a key that may only read is enough: `s3:GetObject`, `s3:GetObjectVersion` and `s3:ListBucket`. Without `s3:ListBucket` a missing object is reported as `unavailable`.

```json
{
  "checked": 3,
  "verified": 2,
  "skipped_own_storage": 1,
  "end_unknown": 1,
  "failed": [
    {"org_id": "0190a8e2-7c3b-7def-8123-456789abcd00", "session_id": "0190a8e2-7c3b-7def-8123-456789abcd01", "reason": "chain_mismatch"}
  ]
}
```

(The command prints it on one line.) `checked` is `verified` plus the length of `failed`. `end_unknown` counts those of `checked` whose last part may be missing, because the gateway did not report the end of the session or could not keep the recording ([failure-modes.md](failure-modes.md#end-reasons)). A broken one can be among them. It does not change the exit code. The `reason` is one of:

| Reason | Meaning |
|---|---|
| `chunk_missing` | A part of the recording is not in the storage. |
| `chain_mismatch` | A part was changed or does not decrypt. |
| `signature_invalid` | The signature does not match the recording or the signing key of the database. |
| `not_finished` | The end of the recording is not in the database. |
| `unavailable` | The storage, the database or the key of the organization failed. stderr has the cause. |

The exit code is 0 when every checked recording is good, and 1 when one is broken or the command fails, for example because the database has no signing key. With an error there is no JSON. **0 also means that there was nothing to check, so a test must look at `checked` too.**

A backup is older than the storage. The original goes on deleting recordings whose retention ends, and the restored database still lists them, so they are reported as `chunk_missing`. `--since` with less than the shortest retention avoids that; an organization that was purged after the backup is still reported.

The command has no time limit of its own, and a storage that takes the connection and never answers holds it. Set one where nobody watches, as `timeout` does here:

```sh
#!/bin/sh
set -e
werbot-server migrate --check
timeout 1h werbot-server recordings verify --since 72h --json > verify.json
jq -e '.checked > 0' verify.json
```

## Upgrade PostgreSQL

A minor update needs no step in Werbot. A major upgrade with `pg_upgrade`, also one that a provider makes in place, gives the PostgreSQL cluster a new number. A server that runs meanwhile goes on, and its log has `this is not the confirmed installation any more: the next start of the server will stop` once an hour. So [confirm the installation](failure-modes.md#confirm-the-installation) right after the upgrade; Werbot does not have to be restarted for it. With a dump into a new cluster, stop Werbot first and confirm before you start it again ([Move the installation](failure-modes.md#move-the-installation-or-change-its-address)).

## Downgrade

Not supported: an older server is not built for the newer schema. It may start on it and then fail or damage data. A server older than 1.3 cannot read the secrets that 1.3 has encrypted again. Restore the backup made before the upgrade instead:

1. Stop the server, `werbot-server web` and every gateway upgraded since, so that only Postgres runs.
2. Check that the backup reads, and keep a dump of the current database in case the restore goes wrong.
3. Re-create the database (the newer release added tables that block a plain `pg_restore --clean`) and restore into it.
4. Set the previous `WERBOT_VERSION`. For a version before 1.3, first remove the jobs of recording and audit retention that waited in the backup, as in the commands below, so that nothing is deleted before you have set the legal holds again. `WERBOT_OUTBOUND` does not exist in these versions. Start the server, and set the legal holds and the longer retentions that came after the backup at once. For 1.3 or newer follow [Restore a backup](failure-modes.md#restore-a-backup). When you go back to 1.0, restore the 1.0 compose files too: their healthcheck uses `/werbot`.

```sh
docker compose stop werbot
# each step runs only if the one before it succeeded
docker compose exec -T postgres pg_restore --list < werbot-2026-11-18.dump > /dev/null &&
docker compose exec -T postgres pg_dump -U werbot -Fc werbot > werbot-before-downgrade-$(date +%F).dump &&
docker compose exec -T postgres dropdb -U werbot --force werbot &&
docker compose exec -T postgres createdb -U werbot werbot &&
docker compose exec -T postgres pg_restore -U werbot -d werbot < werbot-2026-11-18.dump
# back to a version before 1.3 only:
docker compose exec -T postgres psql -U werbot -d werbot -c "DELETE FROM river_job WHERE kind IN ('recording.retention', 'audit.retention')"
# set the previous WERBOT_VERSION in .env
docker compose up -d --wait
```

Everything written after the backup is lost, secrets and recordings included. The files of exports that were made after it stay in the storage under `orgs/<organization id>/exports/`, or in an own bucket under `<prefix><organization id>/exports/`: no row names them any more, so delete them by hand. Start the gateways with the previous version too: a gateway newer than the server is not supported. Rolling migrations back by hand is refused while their data exists: `00940` while an organization is blocked (suspend or resume it first), `00865` while a purge has begun and not ended, `00864` while an organization is suspended or waits for its deletion (resume it first), `00862` while encrypted recordings or recordings in an own bucket exist, and `00861` while a data key exists.

## Gateways

A gateway runs the server's version or one of the two previous minor releases ([Gateway versions](gateway.md#versions)); a gateway newer than the server is not supported. Upgrade the servers first, then the gateways one instance at a time (see [Upgrade a cluster](#upgrade-a-cluster)). Gateways installed from packages, Docker or Helm: [gateway-install.md](gateway-install.md#upgrade). An instance keeps its identity and pool host key in its data directory, so a new version needs no new join token. A standalone gateway offline until its certificate has expired (8 to 24 hours, depending on its last renewal) needs a new join token ([configuration.md](configuration.md#gateway-werbot-server-gateway)); what it had not delivered is then [refused](failure-modes.md#connect-a-gateway-again).
