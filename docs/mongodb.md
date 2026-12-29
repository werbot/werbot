# MongoDB

A resource of type `mongodb` lets a user open a normal MongoDB connection (`mongosh`, drivers, Compass) through a gateway. The gateway holds the credential and logs in to the database itself: the client never sees it and a client login is refused. Every command is decided by the policy for `mongodb.query` before it is sent and is written to the query log. Approvals, the query log and the agent credential work as for the SQL types in [databases.md](databases.md); this page lists what is specific to MongoDB.

## Resource fields

| Field | Meaning |
| --- | --- |
| `host`, `port` | Database address; port `0` or empty means `27017`. |
| `replica_set` | Replica set name, up to 256 bytes. When set, the host may be any member: the gateway follows the primary (see [Topology](#topology-and-compatibility)). |
| `tls_mode`, `ca_pem` | `verify-full` (default), `verify-ca` or `disable`; `ca_pem` as for [PostgreSQL](databases.md#tls-to-the-database), required for `verify-ca`. |
| `auth_db` | Database the password is checked in. Empty means `admin`. |
| `allowed_databases` | Up to 64 globs (`path.Match` syntax, each 1 to 256 bytes) that limit the databases a client may use. Empty allows any. See [Databases](#databases). |
| `secret_tables` | Up to 64 globs over `db.collection` (each must hold a dot, up to 255 characters). A command that reads a matching collection gets the class `secrets`. So does a command with very many or very long names, as for [databases](databases.md#requests-with-very-many-names). |
| `username` | Database user the gateway logs in as, up to 256 bytes. Required for a `password`; empty is allowed with a `client_cert`. |
| `agent_username` | Database user AI agents log in as, with the [agent credential](#agent-credential). Empty: agents get no access. |

Credentials: `password` (SCRAM-SHA-256 in `auth_db`; SCRAM-SHA-1 is not offered) or `client_cert` (a PEM client certificate and key in one value, up to 16 384 bytes; the login is `MONGODB-X509` and needs TLS). Without a credential no login is sent and the database decides. The credential is never written to errors, logs, audit data or the query log. The health probe is a TCP connect.

## Connect

```sh
werbot connect --gateway gw.example.com --login alice mongo
mongosh "mongodb://127.0.0.1:27017/?directConnection=true"
```

`werbot connect` ([connect.md](connect.md)) opens a local port for the resource. Use `directConnection=true` and no user name or password in the connection string: `saslStart`, `saslContinue` and `authenticate` are refused with code 18 (`authentication is handled by werbot; remove credentials from the connection string`) and `speculativeAuthenticate` is dropped.

A driver opens several connections (monitoring, round-trip time and its pool). Each is a Werbot session with its own database login, so one MongoDB client takes several sessions (they count against `WERBOT_GATEWAY_MAX_SESSIONS` and, for their user, against `WERBOT_GATEWAY_MAX_SESSIONS_PER_USER`, 500 by default). Past the limit the client only sees a closed connection: [where the reason stands](databases.md#too-many-connections).

If the database cannot be reached or the login fails, the client's first command gets error 6 `HostUnreachable`: `werbot: connection to <resource> failed`.

### Topology and compatibility

The gateway answers `hello` and `isMaster` itself, as a standalone writable server. The answer has the size limits and wire versions of the database and never `hosts`, `setName`, `primary`, `me`, `compression`, `saslSupportedMechs`, `speculativeAuthenticate`, `topologyVersion` or `msg`. Consequences:

- Drivers see a single server, so they do not start **transactions** or use **retryable writes**; `directConnection=true` is needed for the same reason. A command that carries a transaction number is refused for approved agent writes (see below).
- **Compression is not negotiated.** A client that sends `OP_COMPRESSED` anyway is served when the compressor is `noop` or `zlib` (the message is inflated, bounded, and judged as the inner message); `snappy` and `zstd`, nested compression and the legacy opcodes close the connection.
- A secondary seed with `replica_set` set: the gateway reads its `hello` once, checks the set name and connects once to the primary it names (the primary's address must be reachable from the gateway). Without `replica_set` the host must be a writable primary or a `mongos`.

## Databases

With `allowed_databases` set, the command's `$db` and the database of every collection it names (also in `$lookup`, `$out`, `$merge`, `renameCollection`, `bulkWrite`) must match a glob; otherwise the client gets `werbot: database <db> is not allowed`. `admin` is exempt for a read that names no collection (for example `listDatabases`, `ping`) and for `bulkWrite`, whose namespaces are checked one by one. Two consequences:

- A command the gateway cannot fully read is refused instead of guessed: `werbot: query denied: database check unavailable: unknown command <name>` and `…: opaque command <name>`.
- `renameCollection` always runs in `admin`, so it works only when `admin` is allowed too.

Matching is case sensitive on the text. MongoDB database names are unique ignoring case, so write the globs in the spelling of the existing databases.

## Query checks

Every command is decided by the policy for `mongodb.query`. The text is the command as relaxed Extended JSON in key order, with the session fields (`lsid`, `txnNumber`, `$clusterTime`, `$readPreference`, `autocommit`, `startTransaction`, `apiVersion`, …) removed, every string `pwd` value masked, and the inserted `documents` replaced by their count. The request carries `classes` and, in the Cedar context, `db_name` (`$db`), `tables` (`db.collection`, or `db` for database-level commands) and `write_tables`. [Command rules](policies.md#command-rules) apply with the same classes. The classifier reads the command name (the first key); `explain` is classified as the command it explains.

| Class | Commands |
| --- | --- |
| `read` | `find`, `aggregate` (without `$out` or `$merge`), `count`, `distinct`, `getMore`, `killCursors`, `listCollections`, `listIndexes`, `listDatabases`, `dbStats`, `collStats`, `ping`, `hello`, `buildInfo`, `serverStatus`, session commands (`startSession`, `endSessions`, `commitTransaction`, …). |
| `write` | `insert`, `update`, `delete` and `findAndModify` with a filter, `create`, `collMod`, `createIndexes`, `renameCollection`, `bulkWrite`, an aggregation with `$out` or `$merge`. |
| `destructive` | `drop`, `dropIndexes`, `dropDatabase`, `renameCollection` with `dropTarget`, and `update`, `delete`, `findAndModify` or a `bulkWrite` operation whose filter is missing or `{}`. |
| `privilege` | Users and roles (`createUser`, `usersInfo`, `grantRolesToUser`, …), `setParameter`, `shutdown`, `currentOp`, `killOp`, `killSessions`, `fsync`, `replSet*`, `$currentOp` and `$listSessions` stages, login commands. |
| `secrets` | A collection `system.users` or `system.roles`, and a collection in `secret_tables` (also a view over one when it is created). |
| `opaque` | Text the classifier cannot judge (see below). |

### Limits of the classifier

The result is `opaque` for: a command the table does not list; JavaScript anywhere (a code value, `$where`, `$function`, `$accumulator`); the same key twice in one document; an aggregation stage the classifier does not list (new server stages stay `opaque` until they are added, for example `$listCatalog`); a database-wide or cluster-wide `$changeStream` (a change stream on one collection is `read`); a namespace it cannot read; invalid UTF-8; and a command whose text is over 1 MiB. A command whose text the gateway cannot build is never approved.

- `opaque` is a class of its own: a rule on `write` or `destructive` does not match it. List `opaque` in the rule to cover it.
- Destructive detection is syntactic: only a missing filter or `{}` counts. A filter that matches everything, such as `{"$expr": true}`, `{"$comment": "x"}` or `{"_id": {"$exists": true}}`, is `write`.
- A view reports only its own name when read later; the source collection and pipeline are counted at `create` and `collMod` (`viewOn`).
- `secret_tables` globs are case sensitive: `app.tok*` does not match `APP.tokens`.

## Frames and limits

- A message is at most 48 MiB; a message that breaks the frame rules (a bad length, a legacy opcode, an unknown flag bit, invalid or too deeply nested BSON, more than 100 000 documents or 64 sections in one write) is logged as `deny` and closes the session.
- The gateway handles one command at a time per connection: it forwards a command and copies all its replies before it reads the next. `exhaustAllowed` and `moreToCome` streams are followed.
- A person's output is copied unbuffered. Masked output (`mask_output`, [policies.md](policies.md#output-masking)) is read frame by frame and each frame is at most 48 MiB.

## Denials and approvals

A denied command gets error 13 `Unauthorized` with `werbot: query denied: <message>` (the rule's message, or `not allowed (<classes>)`); the session goes on. A command with `moreToCome` gets no reply.

A command under an `approval` rule is refused at once because a driver cannot wait: `werbot: approval required <id>: <url>; rerun after approval`. Run the same command again once it is approved. The rerun is decided again and reuses the approval for 10 minutes (same user or agent run, resource, database and text). The approval holds the text after a first line `-- database: <db>`. **The inserted documents are not part of the text**: an approval of `insert` covers the collection and the count, not the content. A driver that retries a read with a changed `readConcern.afterClusterTime` sends another text and needs a new approval. A text over 16 384 bytes is refused.

## Agent credential

AI agents reach MongoDB only with a second credential (slot `agent_readonly`) for the user `agent_username`; a `client_cert` agent credential is set with `SetCredential`. Create a user with the `read` role:

```js
db.getSiblingDB("admin").createUser({ user: "agent", pwd: "…", roles: [{ role: "read", db: "app" }] })
```

The check logs in as `agent_username` and reads `connectionStatus` with `showPrivileges`. Every role must be `read` in a database other than `$external`, or `readAnyDatabase` in `admin`. The same name in another database is a user-defined role (MongoDB refuses custom roles named like built-in ones), so it and every other role is a finding and no role at all is `error`. The status is `has_write` with the first five findings, for example `role readWrite@app is not read-only`. Statuses and the refusal of agents unless the status is `ok` are as in [databases.md](databases.md#agent-credential).

An agent session logs in as `agent_username`. The agent baseline allows `read`; the rest is denied unless a rule allows it or asks for an approval. An approved write runs on a connection of its own as `username`, one command, never for a command of a transaction or one without a reply (`approved writes run outside a transaction`). Agent limits ([agents.md](agents.md#limits)): `max_queries` and `max_result_bytes` apply; a reply frame past `max_result_bytes` is replaced by `Unauthorized` `werbot: result exceeds <n> bytes`, and a cut inside an exhaust stream ends the session. `max_rows` and `statement_timeout` are not applied by the gateway for MongoDB ([agents.md](agents.md#redis-mongodb-and-elasticsearch-databases)).

## Query log

A `mongodb` session is recorded as a query log as in [databases.md](databases.md#query-log). A line has `kind` `command`, `db` (`$db`) and the command text, cut to 4096 bytes with `…`; `bytes` is the size of the first reply frame. A command that was sent and whose reply never came has the error `no reply`; one that the gateway did not send whole has no line.
