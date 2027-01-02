---
title: Dynamic database users
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise gives every session of a database its own database user. The gateway creates the user when the session starts, with a random password nobody sees, and drops or locks it when the session ends. The database logs then name the person and the session, and nothing a session did can outlive it under a shared login. It needs a [license](/enterprise/license/) with the feature `dynamic_db_users` and gateways that run `werbot-server-ee`.

Dynamic users work for resources of type `postgres`, `mysql` (MySQL 8.0.21 or later, MariaDB 10.4 or later) and `mongodb`.

## Settings

Owners and admins open **Resources, Dynamic database users** and pick a resource:

| Field | Meaning |
| --- | --- |
| Dynamic users | On: every session of the resource signs in as its own user. |
| Roles | The database roles of the users of people's sessions, comma-separated: 1 to 32 when on, each `[A-Za-z0-9_][A-Za-z0-9_.$@-]{0,127}`. MariaDB takes one role (its users have one default role). MongoDB roles are `role@db`; a bare name is a role of the resource's authentication database. |
| Agent roles | The roles of the users of [agents'](/agents/) sessions, at most 32. Empty: agent sessions keep the resource's credentials. |
| Owner role | PostgreSQL: the role that gets what a dropped user owned. Empty: the admin login gets it. |
| At session end | **Drop the user** (the default) or **Lock the user**. |

Saving asks for your second factor again and is audited as `dynamic_users.set`. A change applies to sessions that start once the gateways have the new snapshot, about a second later. The API is `werbot.ee.v1.DynamicUsersService` (`List`, `Get`, `Set`).

## Admin credential

The gateway manages the users with the resource's **Admin credential** (resource page, Credentials): a login name and a password. A session of a resource with dynamic users is refused with `dynamic credential failed` when the admin credential is missing, is not a password, or cannot create the user. The credential stays on the server and in the gateway's memory; it never reaches the person.

Sessions of such a resource open only on gateway instances that run the module. A pool without one refuses them with `Gateway pool is missing a required module, contact your administrator`.

The admin login does not have to be a superuser or `root`. For PostgreSQL the rights below are enough (a stand test runs a non-superuser admin with exactly them); for MySQL, MariaDB and MongoDB they are required, but not proven minimal.

### PostgreSQL

- `CREATEROLE`;
- `ADMIN OPTION` on the role `werbot-managed` (the mark of the users, see [Users](#users));
- `ADMIN OPTION` on every role in **Roles** and **Agent roles**;
- the privileges of **Owner role** when it is set (`REASSIGN OWNED` needs them);
- membership in `pg_signal_backend`, to end the connections of a user at the session end.

The first session creates `werbot-managed` when it does not exist, and its creator holds it with `ADMIN OPTION`. When another login created it, grant the option (`GRANT "werbot-managed" TO <admin> WITH ADMIN OPTION`); without it every session fails with `dynamic credential failed`.

A login that is not a superuser needs PostgreSQL 16 or later: to drop a user, the admin first takes its privileges with `GRANT <user> TO CURRENT_USER WITH INHERIT TRUE`, which older servers refuse. On PostgreSQL 15 and earlier such a drop fails and the user stays locked.

### MySQL and MariaDB

- MySQL: `CREATE USER`, `ROLE_ADMIN` (or the roles `WITH ADMIN OPTION`), `CONNECTION_ADMIN` and `PROCESS` to end a user's connections, and `SELECT` on `mysql.user`.
- MariaDB: `CREATE USER`, the role `werbot-managed` and the roles of **Roles** and **Agent roles** `WITH ADMIN OPTION`, `CONNECTION ADMIN` and `PROCESS`, and `SELECT` on `mysql.user`, `mysql.roles_mapping` and `mysql.global_priv`. The first session creates `werbot-managed` when it does not exist, and its creator holds it `WITH ADMIN OPTION`; when another login created it, grant the option, or every session fails with `dynamic credential failed`.

Users are created on the host `%`.

### MongoDB

The admin user needs `createUser`, `dropUser`, `viewUser`, `revokeRole` and `changePassword` on the resource's authentication database, `grantRole` on the databases of the roles it grants, and `inprog` and `killop` on the cluster, to end a user's operations.

## Users

A user is named `wb-<login>-<last 6 hex digits of the session id>`, in lower case, with every character outside `a-z`, `0-9`, `_` and `-` as `_`. Past the name limit of the database (PostgreSQL 63, MySQL 32, MariaDB 80, MongoDB 128 characters) the name is `wb-`, the base32 of its SHA-256, and the same session suffix. The password is 32 random bytes.

Werbot marks its users and never changes, ends or drops an account without the mark, even one with the same name:

| Database | Mark | Original name |
| --- | --- | --- |
| PostgreSQL | member of the role `werbot-managed` | role comment |
| MySQL | user attribute `{"werbot_managed": true}` | attribute `name` |
| MariaDB | granted role `werbot-managed` | none |
| MongoDB | `customData.werbot_managed` | `customData.name` |

PostgreSQL gets a SCRAM-SHA-256 verifier made on the gateway, never the password. A PostgreSQL user of a resource with a maximum session duration also expires (`VALID UNTIL`) one minute after it. The user is created without waiting for the write-ahead log flush (`synchronous_commit` off for that one transaction), so a session does not wait for the disk; a server crash in that moment loses only the new user, and the session fails to sign in.

MySQL 8.4 users sign in with `caching_sha2_password`: the first sign-in of a new user needs TLS (or the server's RSA key), so use a TLS connection to the resource. MySQL rewrites passwords in its logs unless `log-raw` is on. MariaDB writes statement text, with the password, to the general query log: keep `general_log` off on servers with dynamic users.

## At the session end

The gateway locks the user first, then ends what it still runs:

| Database | Lock | Drop |
| --- | --- | --- |
| PostgreSQL | `NOLOGIN`, then `pg_terminate_backend` of its connections | `REASSIGN OWNED` in the resource's database to **Owner role** (or the admin), `DROP OWNED`, `DROP ROLE`, in one transaction |
| MySQL, MariaDB | `ACCOUNT LOCK`, then `KILL` of its connections | `DROP USER` |
| MongoDB | roles removed and a new random password in one `updateUser`, then `killOp` of its operations | `dropUser` |

A locked user stays, without sign-in. A PostgreSQL user that owns objects in another database cannot be dropped: `REASSIGN OWNED` works only in the resource's database. It stays locked, and the event is audited as a lock with the error `objects in other databases`.

MySQL and MariaDB find a user's connections by its name, without the host: a connection of an account with the same name on another host ends too. Do not use `wb-` names for other accounts.

The gateway tries the end 3 times, 1 second apart.

## Cleanup

A user can outlive its session when a gateway stops without warning. Every gateway instance sweeps the resources it owns in the pool every 5 minutes (±20 %): it lists the marked users, asks the server which of their sessions still run, and ends the others with the resource's **At session end**. It never touches a user of a running session or a name outside the `wb-` pattern, and it ends nobody while the server does not answer. A sweep is audited as `dyncreds.user.sweep` with the number of users it ended, not their names. After 3 failed sweeps of a resource in a row, owners and admins get an email and the failure is audited.

## Agents

An agent's session uses a dynamic user only when **Agent roles** are set. Werbot does not check that these roles are read-only: the agent's [read-only credential](/agents/) is still verified as before, and the query classifier still limits what the agent runs. An approved agent write still uses the resource's credential, as without the module.

## Cost

Creating the user adds to the time a session takes to start, besides the admin's sign-in: at most 5 ms at the median and 10 ms at the 99th percentile for PostgreSQL and MySQL, 20 ms and 40 ms for MongoDB (it computes the SCRAM verifier itself). Queries of the session are not slowed down.

Each session holds its own connection as its dynamic user, and the gateway opens a new admin connection to create the user and another to end it; admin connections are neither pooled nor limited by the gateway. Size the database's connection limit (`max_connections` in PostgreSQL, MySQL and MariaDB) for up to two connections per concurrent session: when sessions start and end at the same time, about half of the limit is the number of sessions the resource can serve.

## Audit

| Event | When |
| --- | --- |
| `dynamic_users.set` | The settings of a resource changed. |
| `dyncreds.user.create` | A user was created for a session (`name`, `session_id`), with `error` when that failed. |
| `dyncreds.user.drop` | A user was ended; `mode` is `drop` or `lock`, with `error` when the end failed. |
| `dyncreds.user.sweep` | A cleanup ended users (`count`), or failed 3 times in a row (`error`). |

No audit event holds a password.

## License

Without the feature the page and the API refuse, and sessions use the resource's credentials. After the license expires, sessions keep their dynamic users and the cleanup keeps running; a resource can still be turned off, but nothing else changes until a new license is uploaded. Users left from before the module was turned off or removed keep their `wb-` names and marks; drop them by hand.
