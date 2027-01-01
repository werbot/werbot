# Database roles and row-level security

Werbot keeps the rows of each organization apart inside PostgreSQL with row-level security (RLS), in every edition. The server works through three database roles and switches between them per transaction; policies on every table with an organization show a transaction only the rows of its organization. RLS is the second line: every query still filters by organization in the code.

## Requirements

- **PostgreSQL 18.7 or newer.** On an older one `werbot-server server`, `werbot-server migrate` and `werbot-server migrate --check` stop before they change anything, for example with `PostgreSQL 18.6 is too old: Werbot needs 18.7 or newer (CVE-2026-120154)` and what to do (`internal/platform/db/roles.go`). The compose files in `deploy/` use `postgres:18-alpine`, which follows the 18.x patch releases, but only `docker compose pull` fetches a newer one: `docker compose up -d` keeps the image that the host has.
- **Roles.** The login of `WERBOT_DATABASE_URL` either may create roles (`CREATEROLE` or superuser), or a database administrator created them once with the SQL that `werbot-server migrate --print-roles-sql` prints ([Without CREATEROLE](#without-createrole)).
- **PgBouncer in session mode only**, as before ([scaling.md](scaling.md#postgresql)): every pool connection keeps `SET ROLE werbot_app` for the session, and `LISTEN` and River need session mode too.

## Roles

| Role | Login | Rights | Used for |
| --- | --- | --- | --- |
| `werbot_owner` | `NOLOGIN NOBYPASSRLS` | Owns every object of schema `public`; `USAGE, CREATE` on `public` | Migrations at start; detaching old audit partitions in retention |
| `werbot_app` | `NOLOGIN NOBYPASSRLS` | `SELECT, INSERT, UPDATE, DELETE` on tables, except `users`: `SELECT`, `DELETE` and `UPDATE` of named columns, never `instance_admin`, and no `INSERT`; `USAGE, SELECT` on sequences, no `TRUNCATE` | All work of an organization; sees only the rows of the organization of its transaction |
| `werbot_system` | `NOLOGIN NOBYPASSRLS` | The rights of `werbot_app`, and `INSERT` and `UPDATE` of every column on `users` | Installation work (sign-in, setup, maintenance jobs, partitions); sees every row through its own policy |
| login of `WERBOT_DATABASE_URL` | yes | Member of the three roles `WITH INHERIT FALSE, SET TRUE` | Holds no table privilege itself: it works only after `SET ROLE` |

`werbot_app` and `werbot_system` are members neither of `werbot_owner` nor of each other, so neither gets the other's policies or the owner's rights. At every start the server checks the roles and refuses to start when one of these holds (the error names the first one):

- a role is missing, or is `LOGIN`, `SUPERUSER` or `BYPASSRLS`;
- the login may not `SET ROLE` to a role, or inherits its privileges (`membership must be NOINHERIT`);
- `werbot_app` or `werbot_system` is a member of `werbot_owner` or of each other (`werbot_app must not be a member of werbot_owner`);
- `werbot_owner` lacks `USAGE, CREATE` on schema `public`, or `werbot_app` or `werbot_system` lacks `USAGE` on it.

The error reads `database roles missing: run "werbot-server migrate --print-roles-sql"`, followed by the reason.

## What the server does at start

`werbot-server server` and `werbot-server migrate` (Enterprise: `werbot-server-ee server` and `werbot-server-ee migrate`) run these steps under the start-up advisory lock, before any migration:

1. Check the version of PostgreSQL ([Requirements](#requirements)).
2. Without the roles or the login's membership: create them when the login may create roles; otherwise stop with the error above.
3. Grant schema `public` to the roles. A login that owns the werbot database grants it itself; a login that does not own it relies on the administrator's roles SQL, run in that database, and gets the error above until then.
4. Give `werbot_owner` every object in schema `public` that the login owns: tables and partitions, views, materialized views, foreign tables, sequences that do not belong to a table column, functions, procedures, and enum, domain and composite types. Members of extensions stay with the extension.
5. Check the roles ([Roles](#roles)).

The steps run in one transaction, and a second run changes nothing. The migrations then run as `werbot_owner`. After start, every connection of the server's pool runs `SET ROLE werbot_app` with no organization: a query outside a transaction helper sees no organization row and may write none.

## Without CREATEROLE

On managed PostgreSQL the application login often may not create roles. Print the SQL with the new binary; it reads only the user name from `WERBOT_DATABASE_URL` and does not connect:

```sh
WERBOT_DATABASE_URL=postgres://werbot:<password>@db.example.com:5432/werbot \
  werbot-server migrate --print-roles-sql > werbot-roles.sql
```

For the login `werbot` it prints:

```sql
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_owner') THEN
        CREATE ROLE werbot_owner NOLOGIN NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_app') THEN
        CREATE ROLE werbot_app NOLOGIN NOBYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') THEN
        CREATE ROLE werbot_system NOLOGIN NOBYPASSRLS;
    END IF;
END $$;
GRANT werbot_owner, werbot_app, werbot_system TO "werbot" WITH INHERIT FALSE, SET TRUE;
GRANT USAGE, CREATE ON SCHEMA public TO werbot_owner;
GRANT USAGE ON SCHEMA public TO werbot_app, werbot_system;
```

A database administrator runs it once in the werbot database, with an account that may create roles and grant on schema `public`. The SQL is idempotent. Roles belong to the PostgreSQL cluster, not to one database: several werbot databases on one cluster share them, and each login needs its own `GRANT` line (print the SQL with each `WERBOT_DATABASE_URL`). Such installations are not kept apart from each other: the login of one has the same roles in every werbot database of the cluster that it may connect to, and PostgreSQL lets every role connect to every database by default. Give each installation its own cluster, or let each login connect only to its own database (revoke `CONNECT` on each werbot database from `PUBLIC` and grant it to that database's login).

Without the roles and without `CREATEROLE`, `werbot-server migrate` writes the same SQL and the reason to stderr and exits with code 2; `werbot-server server` does not start.

## Organization context

Server code reaches the database only through the helpers of `internal/platform/dbx`:

- `InOrg` (and `InOrgReadOnly`, `ReadInOrg`, `WriteInOrgAsync`) sends `BEGIN; SET LOCAL ROLE werbot_app; SELECT set_config('werbot.org_id', …, true), set_config('werbot.user_id', …, true)` in the round trip of `BEGIN`. The organization comes from the caller's session or token, the gateway's pool, the job's `org_id`, or a module's own mapping table, never from the request.
- `System` (and `SystemAsync`) sends `BEGIN; SET LOCAL ROLE werbot_system` and needs a reason. Each such transaction is logged at debug level (`db system tx`, `reason`) and counted in `werbot_db_system_tx_total{reason}` ([scaling.md](scaling.md#metrics)). The work of instance admins uses the reason `instance` (`internal/instance`, the license, the OAuth signing key, the audit events of the installation), the verified domains use `domains` (`internal/orgdomain`).

The role and the context are local to the transaction: nothing stays on the pool connection after `COMMIT` or `ROLLBACK`. A transaction of `werbot_app` without an organization sees no organization row: its inserts fail with `new row violates row-level security policy` (SQLSTATE `42501`), and its updates and deletes find no row.

## Policies

Migration `00761` classifies every table of schema `public` and puts `ENABLE` and `FORCE ROW LEVEL SECURITY` and these policies on all but the exempt ones (`migrations/00761_rls_policies.sql`):

| Tables | `werbot_app` | `werbot_system` |
| --- | --- | --- |
| Every table and partition with `org_id`, except the ones below | `org_isolation`: rows whose `org_id` is the transaction's organization | `system_all`: every row |
| `users`, `user_ssh_key`, `webauthn_credential`, `totp_secret`, `mfa_recovery_code` | `user_read`: the current user's rows and those of members of the current organization; `user_write`: only the current user's rows. On `users` it creates no row and changes only the columns granted to it (`migrations/00780_instance_admin.sql`): accounts are created and the instance admin flag is set as `werbot_system`, and a later column that `werbot_app` writes needs its own `GRANT UPDATE (<column>)` | `system_all` |
| `organization` | `org_self`: the current organization | `system_all` |
| `one_time_token` | rows of the current organization, or the current user's rows without an organization | `system_all` |
| `oauth_auth_request`, `oauth_device_code`, `host_renew_nonce` | none | `system_all` |
| `installation`, `license`, `ca_key`, `oauth_signing_key`, `signing_key`, `server_instance`, `ip_blocklist`, `geoip_db`, `rate_limit`, `oauth_client_metadata`, `goose_db_version`, and the version table of each module (`goose_db_version_ee_<module>`) | read only, no RLS | read and write |
| `river_*` | read and write, no RLS (the River library writes them) | read and write |

`org_domain` (migration `00781`) is an ordinary organization table. Sign-in, the daily check `org_domain.check` and the rule that one organization holds a domain verified read it across organizations as `werbot_system`.

The tables of modules get their policies from the module's own migrations, with the same functions ([For developers](#for-developers)). `FORCE` applies the policies to the table owner too. The monthly partitions of `audit_event` and `query_event` get the policies when they are created. A row whose `org_id` is `NULL`, such as an installation audit event, is visible to no organization, only to `werbot_system`.

**Your own tables.** The [purge](organization-data.md#delete-the-organization) of a deleted organization reads the catalog. It waits with the reason `tables` when it finds a table that it cannot empty, or a foreign key that would stop it. Keep your own tables out of schema `public`, and refer to Werbot tables only with `ON DELETE CASCADE`, or `SET NULL` on a column that may be empty. Rows that refer with `CASCADE` go with their organization.

## River jobs

A job of an organization names it in the `org_id` key of its JSON arguments. The worker middleware (`internal/tenancy`) runs the job in that organization. Installation-wide kinds (`tenancy.SystemJobs`, and the periodic kinds of modules) run without one. Any other job without an `org_id` is cancelled with `tenancy: job without org`, and the server logs a warning `job without org` with the job's `kind` and `id`. A module that enqueues such a job gets `sdk: job args without org`.

## What RLS covers

RLS covers every way the product reaches the database: the API, the web UI, the CLI, agents, gateways (through the server) and modules. An organization that names objects of another organization in a request gets nothing of them. The login of `WERBOT_DATABASE_URL` can `SET ROLE` to `werbot_owner`, `werbot_app` and `werbot_system`, so RLS contains the queries of the server's own code paths, not arbitrary SQL run inside the server process (for example, a module that still uses the deprecated `Host.DB()`). These cases are outside RLS and are handled as follows:

- **Database administrators.** A superuser, a role with `BYPASSRLS` or anyone with direct access to the database reads every row; RLS protects product access, not the database from its administrators. Keep the credentials of `WERBOT_DATABASE_URL` as secret as `WERBOT_SECRET_KEY`. The compose files log in as the PostgreSQL superuser of their container; the policies still apply to the server, because every pool connection runs `SET ROLE`.
- **References between organizations.** Constraint checks (unique keys, foreign keys) see every row. Composite foreign keys that carry `org_id` (`(resource_id, org_id)` → `resource (id, org_id)`) keep a row from referring to another organization's row. For the few keys between organization tables that do not carry `org_id`, the server takes the id from a row of the same organization or checks it before it writes; `TestCompositeOrgForeignKeys` (`migrations/orgkeys_test.go`) lists each with its reason and fails on any other. Enterprise checks the keys of its modules the same way (`TestModuleOrgForeignKeys`).
- **`NOTIFY`.** Notifications are not filtered by policies. The server puts only ids in their payloads, and the listener reads the rows again in a transaction of its own.
- **`COPY FROM`.** PostgreSQL does not support it on a table with RLS; the server writes such tables with `INSERT`. Only the installation table `ip_blocklist` is loaded with `COPY FROM`, as `werbot_system`.
- **`TRUNCATE`.** It ignores policies, so neither `werbot_app` nor `werbot_system` has it.
- **Views and functions.** Every view in `public` must use `security_invoker`. Only `werbot_month_partitions` and `werbot_drop_month_partition` are `SECURITY DEFINER`, with a fixed `search_path`; of the working roles only `werbot_system` may call them. Trigger functions fix the same `search_path`, so a temporary table of a session cannot stand in for a Werbot table (`TestTriggerFunctionsFixSearchPath`).
- **Installation-wide answers.** A few answers describe the installation, not one organization. They are the license (`LicenseService`, for [instance admins](organizations.md#instance-admins) only), the work of instance admins in `InstanceService` (organizations, installation settings and audit, accounts), and the state of the license in `SystemService.GetFeatures`, the same for every member. The license's expiry, its limits and the usage of the whole installation go only to instance admins. The rest of that answer is about the caller's organization: its features, plan name and plan state, and for its owners and admins also its plan limits and active people and agents ([usage.md](usage.md)).
- **Sign-in across organizations.** Before a session exists, the server reads as `werbot_system`: `AuthService.StartLogin` finds the organization that verified the domain of an address, and the sign-in checks an account against every organization. `AuthService.ListIdentityProviders` answers without a session only in an installation with one organization, and with a session it lists the providers of that session's organization.
- **Session connections.** A few connections work outside the transaction helpers and read no organization data: the start-up advisory lock (as `werbot_owner` once the roles exist), the `LISTEN` connection and the lock of the module leader (as the login), and the partition detach of audit retention (as `werbot_owner`).

The catalog test `TestRLSCatalog` (`migrations/rls_catalog_test.go`) checks the roles, the policies of every table, views and `SECURITY DEFINER` functions in CI (the `rls-catalog` job, on every code change). Enterprise checks the tables of its modules the same way (`TestModuleTablesHaveRLS`), the version tables `goose_db_version_ee_<module>` included.

## Upgrade from an earlier release

The first start of this release gives the objects to `werbot_owner`, puts RLS on the existing data and adds `org_id` to queued jobs. Stop every server replica first: [upgrading.md](upgrading.md#database-roles-and-row-level-security).

## For developers

- **A new table with `org_id`.** Its migration calls `SELECT werbot_org_rls('<table>');`. A user table calls `werbot_user_rls('<table>')`, a table only installation work uses calls `werbot_system_rls('<table>')`, and the Down migration calls `werbot_rls_off('<table>')`. Only `werbot_owner` runs these functions, which means migrations. `TestRLSCatalog` (Enterprise: `TestModuleTablesHaveRLS`) fails for a table without policies.
- **Data changes in migrations** after `00761` start with `SET LOCAL ROLE werbot_system`: `FORCE` filters the owner, and `werbot_owner` has no policy.
- **Queries** go through `dbx.InOrg` and the other helpers ([Organization context](#organization-context)). The lint rule `werbot-db-direct` refuses direct queries on a pool. `dbx.System` is allowed only in the packages of the `system_callers` block in [`.golangci.yml`](../.golangci.yml), each with the reasons it lists; `TestSystemCallersList` (`internal/platform/dbx/callers_test.go`) checks the block against the code both ways. A new caller or reason needs a review of why the work cannot run in one organization.
- **Every query keeps its `org_id` filter.** RLS is the second line.
- **Jobs** of an organization put `org_id` into their arguments ([River jobs](#river-jobs)).
- **Modules** use `Host.InOrg(ctx, orgID, fn)` for work of one organization (the user comes from the caller's principal), `Host.InOrgReadOnly` for reads that must see one snapshot, `Host.System(ctx, "module:<module>:<reason>", fn)` for installation work (the module's own name only; it counts as `module` in `werbot_db_system_tx_total`), and `Host.WithOrg(ctx, orgID)` to name the organization for host methods outside an RPC or a job. A module table with `org_id` calls `werbot_org_rls` in the module's migration, like a core table. `Host.DB()` is deprecated: its pool runs as `werbot_app` without an organization, so it reads no organization rows, only tables without RLS ([sdk.md](sdk.md#host-services)).
- **A new `werbot.v1` RPC** needs a case in `test/tenancy` (`Case` with `Auto`, `AutoWith` or a check of its own, or `Public` with a reason): organization A calls it with organization B's ids and must get nothing of B, and B's data stays unchanged. `TestTenancyCoversAllRPC` fails for an RPC without a case. `make tenancy` runs every case; CI runs it as the `tenancy` job.
- **Tests.** `dbtest.New` returns a pool that runs as `werbot_app`. Test SQL uses `dbtest.SystemPool` (`werbot_system`), and schema changes use `dbtest.OwnerPool` (`werbot_owner`). `dbtest.NewTenant` seeds an organization with one object of each kind. In module tests `werbottest.Start` runs the server as `werbot_app`, and `Server.Pool` runs as `werbot_system` ([sdk.md](sdk.md#testing-modules)).
