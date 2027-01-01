# Databases

Werbot reaches databases through connectors of the `stream` kind. This page covers the `postgres` and `mysql` types. The `redis`, `mongodb` and `elasticsearch` types have pages of their own ([redis.md](redis.md), [mongodb.md](mongodb.md), [elasticsearch.md](elasticsearch.md)); they share the query log, the approvals by rerun, the [agent credential](#agent-credential) statuses and the metrics described here.

## Too many connections

Every connection of a client is a session, and one user can have 500 of them on a gateway at the same time ([gateway.md](gateway.md#readiness-shutdown-and-limits)). A connection pool reaches that sooner than a person. The gateway refuses one more before the database protocol starts, so the client itself does not get the reason:

| Where | What it says |
| --- | --- |
| `psql` | `server closed the connection unexpectedly` |
| `mysql` | `ERROR 2013 (HY000): Lost connection to MySQL server at 'reading initial communication packet'` |
| `mongosh` | `MongoServerSelectionError: read ECONNRESET` |
| `redis-cli` | `Error: Connection reset by peer` |
| Window of `werbot connect` | `You have too many open sessions on this gateway, close some and try again` |
| Window of `ssh -L` | `open failed: administratively prohibited: You have too many open sessions on this gateway, close some and try again` |
| Log of the gateway | `session: refused, the user has too many open` with `user_id`, `user` and `limit`, at most once a minute for each user |
| Metric | `werbot_gateway_sessions_rejected_total{reason="user_limit"}` |

Make the pool of the client smaller, or raise `WERBOT_GATEWAY_MAX_SESSIONS_PER_USER`. `Access denied` and `Gateway is busy, try again later` reach a database client the same way.

## PostgreSQL

A resource of type `postgres` lets a user open a normal PostgreSQL connection through a gateway. The gateway holds the database credential: the client never sees it and sends no password. Every operation that reaches the database is written to a query log that is stored with the session recording and shown in the web UI.

### Resource fields

| Field | Meaning |
| --- | --- |
| `host` | Database host (a name or an address). |
| `port` | Database port; `0` or empty means `5432`. |
| `database` | Default database, up to 63 bytes. Empty means `postgres`. |
| `allowed_databases` | Up to 64 globs (`path.Match` syntax, each 1 to 63 bytes) that limit the databases a client may ask for. Empty allows any. |
| `sslmode` | TLS between the gateway and the database: `verify-full` (default), `verify-ca` or `disable`. |
| `ca_pem` | PEM CA certificates that verify the database, up to 65 536 bytes. Required for `verify-ca`; for `verify-full` empty uses the system roots. |
| `record_params` | Records the values of bind parameters in the query log. On when unset. |
| `username` | Database role the gateway logs in as, 1 to 63 bytes. |
| `secret_tables` | Up to 64 globs over `schema.table` (`path.Match` syntax, each up to 255 bytes). A query that reads a matching table gets the class `secrets`. A query with very many or very long table names gets it too: see [Requests with very many names](#requests-with-very-many-names). |
| `agent_username` | Database role AI agents log in as, up to 63 bytes, with the [agent credential](#agent-credential). Empty: agents get no access. |

### TLS to the database

- `verify-full` checks the certificate chain and the host name. Use it for every database you can.
- `verify-ca` checks the certificate chain against `ca_pem` but not the host name. Use it when the gateway reaches the database by an IP address or through NAT, so the name in the certificate does not match `host`. `ca_pem` is required: a resource with `verify-ca` and no `ca_pem` is invalid.
- `disable` sends queries, results and the password exchange in plain text between the gateway and the database. Use it only on a network you trust, and run the gateway next to the database. The web form shows a warning for this choice.

The client to gateway leg is the SSH channel of `werbot connect`, so the client connects to its local port with `sslmode=disable`.

### Credentials

Set the credential on the resource's Credentials tab (or with `SetCredential`). Kinds:

- `password`: the role's password.
- `client_cert`: a PEM client certificate followed by its private key in one value, up to 16 384 bytes. It needs TLS: with `sslmode=disable` a connect fails with `client certificate requires TLS`.

The web UI sets the [agent credential](#agent-credential) as a password only; set a `client_cert` agent credential with `SetCredential`.

The gateway reads the credential for each session; it is never cached on the gateway and never appears in errors, logs, audit data or the query log. The gateway ignores the `PG*` environment variables, a password file and a `pg_service` file of its own process: only the resource decides the connection. An unreadable `PGSERVICE` in the gateway environment makes every PostgreSQL connect fail closed.

### Connect

```sh
werbot connect --gateway gw.example.com --login alice pg
psql "postgres://127.0.0.1:5432/app?sslmode=disable"
```

`werbot connect` ([connect.md](connect.md)) opens a local port for the resource. Any PostgreSQL client works: `psql`, drivers and GUI tools. Access is decided by the Werbot policy for `postgres.connect`; the gateway logs in to the database with the resource's `username` and credential.

The client's other start parameters (`options`, `application_name`, `client_encoding`, `search_path` and other settings) are passed to the database. They take effect as the resource's database role, the same as a `SET` from that role; a few settings can be changed only at connection start, so grant the role only what its users may set. A session whose start parameters carry a non-empty `options` or a protected setting (the list under `privilege` in [Query checks](#query-checks)) has every operation classified `opaque`: query rules decide on it, and a person without query rules takes the fast path as before. A database name longer than 63 bytes is cut to 63 bytes, as PostgreSQL does (on the byte, even inside a multibyte character), before the `allowed_databases` check.

The gateway refuses before it creates a session, so no session row exists for these cases:

| Client sends | Answer |
| --- | --- |
| A replication connection | `FATAL 42501 werbot: replication connections are not allowed` |
| A database outside `allowed_databases` | `FATAL 42501 werbot: database "<db>" is not allowed` |
| Any other startup packet | The connection closes with `unsupported startup packet`. |

An `SSLRequest` or `GSSENCRequest` is answered `N` (at most twice); the client continues in plain text on its local port. The startup packet is 8 to 10 000 bytes and the protocol is 3.0 or 3.2. For a 3.2 client the gateway answers with `NegotiateProtocolVersion` and speaks 3.0 on both legs.

If the database cannot be reached the client gets `08006 werbot: connection to <resource> failed`. A database error is passed on with its own severity and SQLSTATE as `werbot: connection to <resource> failed: <message>`. The address and the secret are never in the text.

### Cancel

A client cancels a query with a new connection that sends a `CancelRequest`. The gateway hands every session a random 64-bit key and maps it to the database connection of that session on the same gateway instance. An unknown key does nothing and gets no answer; a cancel never opens a session. A key cancels only a session of the same resource: a cancel request that arrives through another resource cancels nothing. The cancel is written to the query log of the session it cancels as a `cancel` line.

### Messages, COPY and limits

- `COPY` data passes through; the log holds the command and the byte count. A [moderated session](#moderated-sessions) refuses `COPY`.
- `DataRow` and `CopyData` are copied through, never buffered whole.
- `Query`, `Parse`, `Function call`, `Execute` and `Close` messages may be up to 16 MiB; a larger one ends the connection with `FATAL 54000 werbot: message exceeds 16 MiB`. A larger `Bind` is streamed and its parameters are logged as one `…[truncated]` value.
- In a session of a person whose output is masked, a row of a reply may be up to 16 MiB; a larger one ends the connection without an error message. Under an [output filter](gateway.md#output-filters) without masking a row over 64 MiB does the same.
- At most 10 000 prepared statements and portals per connection (`FATAL 54000 werbot: too many prepared statements`).
- At most 65 536 client messages per connection wait for a reply from the database (`FATAL 54000 werbot: too many pending messages`).
- The query log lines of the operations that wait for a reply (text, parameters, names and 200 bytes for the rest of each line) are at most 8 MiB long per connection (`FATAL 54000 werbot: operations waiting for a reply exceed 8 MiB`).
- `Parse` and `Bind` messages that wait for a reply keep at most 16 MiB per connection: text, parameters and names (`FATAL 54000 werbot: Parse and Bind messages waiting for a reply exceed 16 MiB`).
- Prepared statements and portals keep at most 16 MiB per connection: their names, logged text and parameters (`FATAL 54000 werbot: prepared statements and portals exceed 16 MiB`). A `Close` gives the bytes back.
- The three limits on what waits for a reply do not end a session at once. The gateway stops reading from the client until replies make room, so a client that sends a batch faster than the database runs it is slowed down. The session ends when for 60 seconds no reply made room and the client took no data, or for 10 to 15 seconds when that cannot change: after an error in a batch the database skips everything up to the next `Sync`, or the client does not read its replies. The operation past the limit is not sent to the database and has no line; every one before it has its line. During a large batch the gateway adds a `Flush` of its own after each 64 KiB, or the database would keep its replies until the `Sync`.
  - After an error in a batch of more than 8 MiB the client gets the error of the database first and the `FATAL` after it. Send large batches in smaller parts, each with its `Sync`.
  - A client that sends everything before it reads anything can stop for ever when the results are large. This is so without the gateway too: the database waits for the client to read, the client waits to write. Through the gateway such a session ends 15 to 20 seconds after it reaches one of the limits, and the client gets no message; before a limit it waits as without the gateway. The end reason is `error`, and the log of the gateway names the limit.
- When the gateway ends the session because the [installation waits for its confirmation](failure-modes.md#gateways-and-sessions-while-the-installation-waits), the client gets `FATAL 57P01 werbot: Session closed: Werbot is waiting for its operator to confirm this installation, contact your administrator`, never inside another message. `psql` shows it at the next command. After the confirmation start `psql` again: `\c` does not connect it.
- A malformed protocol message closes the connection without an answer.
- A server that closes the connection while the client still sends, for example after `pg_terminate_backend`, can cut the end of its last answer: its operating system discards what it has not sent yet. A direct connection has the same limit. The gateway delivers everything that it has received.
- Logged text is cut at 64 KiB on a UTF-8 boundary and ends with `…[truncated]`. Bind parameters are logged up to 64 KiB in total: the values past that bound are replaced by one `…[truncated]` value. Binary values are logged as `\x<hex>`, NULL as `\N`, and a text value that starts with a backslash gets one more in front, so no two values look the same.

### Query checks

Every operation that would reach the database (a simple `Query`, an `Execute` of a prepared statement, a fast-path function call) is decided by the policy for `postgres.query` before it is sent. The gateway follows prepared statements as the database does: a `Parse` to a name that is still in use replaces nothing (the database refuses it), and after an SQL `PREPARE`, `DEALLOCATE` or `DISCARD` every named statement is forgotten. An `Execute` of a statement or portal the database has not confirmed, or that the gateway no longer knows, is `opaque` and is never approved. The request carries the operation's `classes` and, in the Cedar context, `db_name`, `tables` (every table it reads or writes, as `schema.table`; an unqualified name is `public`, or `pg_catalog` for `pg_*`) and `write_tables`. The classifier does not know the session's `search_path` (the default `"$user", public` included): an unqualified name may reach a table of another schema, and a `secret_tables` glob on that schema then misses it. Cover such a table with a glob such as `*.<table>`. [Command rules](policies.md#command-rules) apply to queries with the same classes as commands.

| Class | Queries |
| --- | --- |
| `read` | `SELECT`, `SHOW`, `EXPLAIN` without `ANALYZE` (the functions it names keep their classes: planning can run them), `FETCH`, `COPY … TO STDOUT`, `BEGIN`/`COMMIT`/`ROLLBACK`; an empty text. |
| `write` | `INSERT`, `UPDATE` and `DELETE` with `WHERE`, `MERGE`, `CREATE`, most `ALTER TABLE` changes, `COPY … FROM STDIN`, `VACUUM`, `LOCK`, `NOTIFY`, prepared transactions. |
| `destructive` | `DROP`, `TRUNCATE`, `UPDATE` or `DELETE` without `WHERE`, `ALTER TABLE … DROP …`. |
| `privilege` | `GRANT`, roles, owners, row security, `ALTER SYSTEM`, extensions, `SET`/`RESET`/`set_config` of a protected setting (`statement_timeout`, `default_transaction_read_only`, `transaction_read_only`, `role`, `session_authorization`, `search_path`, `standard_conforming_strings`, `client_encoding`, `backslash_quote`), `BEGIN READ WRITE`. |
| `secrets` | A read of `pg_authid`, `pg_shadow`, `pg_user_mapping(s)` or a table in `secret_tables`. |
| `egress` | `COPY` to or from a server file or program, `lo_import`, `lo_export`, `dblink`, foreign servers and user mappings. |
| `opaque` | Text the classifier cannot judge (see below). |

The classes of a text with several statements are the union of all of them. Built-in functions of `pg_catalog` have classes of their own (`pg_read_file` is `secrets`, `pg_terminate_backend` is `privilege`, …); a call of any other function is `opaque`, and so is attribute notation `(expr).name`, which PostgreSQL may run as the call `name(expr)`. A two-part name `t.name` is judged a column (see the limits below).

A person whose policy has no rule for queries on the resource takes the fast path: the operation goes to the database without waiting for the classifier, and its querylog line gets its classes afterwards. Classifications are kept in a cache of 4096 texts per type on each gateway, decisions in a cache of 1024 per session for 60 seconds; a new policy snapshot clears the decisions. A custom Cedar policy that can apply to the session's query action (any action, or an action scope that names it) turns the decision cache and the fast path off for that session: each operation is decided with its text. A custom policy scoped only to other actions, such as `mcp.call`, changes neither.

### Limits of the classifier

The classifier parses with libpg_query (the PostgreSQL 17 grammar, compiled to WebAssembly). It never guesses: the result is `opaque` for a parse error, syntax that only PostgreSQL 18 knows, `DO`, `CALL`, SQL `EXECUTE`, an unknown function, a text over 1 MiB, more than 2000 operators in one text, a text the parser needs more than 8 seconds or 128 MiB of memory for, a text the parser has no time for (within 100 ms, for a text over about 500 bytes within 10 seconds), a parser that is not warmed up yet, and a parser that failed (`werbot_gateway_sql_parser_broken{type}` is 1 until the gateway restarts).

- `opaque` is a class of its own: a rule on `destructive` or `write` does not match a text that does not parse, or not in time. List `opaque` in the rule to cover it.
- A text over about 500 bytes waits for its turn, so that the texts of one person do not hold up others: while others wait, each person has one turn. A large `INSERT` with a list of `VALUES` is checked in parts, between its rows; 1 MiB of ordinary rows takes about a second. Any other large text, or an `INSERT` with a function the classifier does not know, is checked as a whole. 1 MiB of that takes several seconds, a person has one such text checked at a time, and a gateway one to four ([scaling.md](scaling.md#database-connections)): when all are taken, the text waits and may become `opaque`.
- Unqualified function names are judged as the `pg_catalog` functions of that name: the classifier assumes `pg_catalog` comes first in `search_path`. A role or database default `search_path` (or the default `"$user"` schema) can change that.
- Custom operators and casts are not checked: an operator or a cast can run a function.
- Attribute notation is not checked for `t.name`: PostgreSQL runs it as `name(t)` when the row of `t` has no column `name` (a computed field). Without the catalog the classifier cannot tell that from a column, so `t.name` is a column read; `(expr).name` is `opaque`.
- While the session's `standard_conforming_strings` is not `on`, or its `client_encoding` is `SJIS`, `SHIFT_JIS_2004`, `BIG5`, `GBK`, `UHC`, `GB18030` or `JOHAB`, every operation is `opaque`: the database could split such text unlike the classifier. The gateway drops the client's start parameters `standard_conforming_strings` and `backslash_quote` and sends `standard_conforming_strings=on`.

For people, classes are what policy rules work with. For agents, the guarantee is the rights of the [agent credential](#agent-credential): the classifier only decides what is tried.

### Requests with very many names

The names in a request are matched with the globs of `secret_tables` up to a bound: the bytes of all its table names times the bytes of all globs is at most 32 million. A request above it is not matched and gets the class `secrets`. The bound is the same for MySQL, Elasticsearch and MongoDB. An ordinary request is far below it: with 64 globs of 30 bytes it may hold 16 KB of names. A name that is matched a second time as `<session database>.<name>` counts with both. PostgreSQL has built-in globs for its password tables, so a query with more than about 340 KB of table names is `secrets` without any `secret_tables`.

### Denials

A refused operation gets `ERROR 42501 werbot: query denied: <message>` (the rule's message, or `not allowed (<classes>)`) in the order of the replies, and the session goes on. A simple query gets the error and `ReadyForQuery`; in the extended protocol the gateway drops the messages up to the next `Sync`, as the database does after an error. The querylog has a line with `decision` `deny` for it. Two differences from an error of the database itself:

- A denial inside an explicit transaction does not abort that transaction.
- A denial inside an extended batch lets the statements of the batch before it commit at `Sync`.

### Approvals

A query under an `approval` rule waits for a person. The client gets a `NoticeResponse` `NOTICE 00000 werbot: Waiting for approval <id>, timeout <duration>: <url>` and every 30 seconds `werbot: Still waiting for approval <id>`; the replies to earlier messages still arrive, later messages wait. The gateway drops every notice of the database whose message starts with `werbot:`, so a notice with that prefix always comes from the gateway.

The approval holds the exact text after a first line `-- database: <db>`, so an approval in one database never covers the same text in another. For an `Execute` it holds the text plus its parameter values as the querylog shows them (a text value that is not valid UTF-8 shown as `\X<hex>`, and a valid one that starts with `\X` with one more backslash in front), so an approval for one set of parameters never covers another. The approver sees, and the server stores with the request, these values even when `record_params` is off. The parameter types of `Parse` are not part of it. A text over 16 384 bytes is refused with `query too long to approve (16384 bytes)`; a refusal is `approval denied`, `approval timed out` or `approval unavailable, try again later`. A person who asks again for the same text on the same resource and database within 10 minutes of its approval reuses it without a new request. An approval of a prepared statement lasts 10 minutes too: a statement approved once and executed for longer needs a new approval after that, and the connection waits for it. A statement prepared while the session was classified `opaque` stays `opaque` at every execute. A pending approval that is asked again on another gateway moves to it, and the wait on the first gateway ends with `approval timed out`.

### Agent credential

AI agents reach a database only with a second credential (slot `agent_readonly`, the **Agent credential** block of the Credentials tab, or `SetCredential` with `slot`) for the role `agent_username`. Grant that role reads only:

```sql
CREATE ROLE werbot_agent LOGIN PASSWORD '…';
GRANT CONNECT ON DATABASE app TO werbot_agent;
GRANT USAGE ON SCHEMA public TO werbot_agent;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO werbot_agent;
```

A gateway of the pool checks the credential when it is set and every 10 minutes (30 seconds per check). It logs in as `agent_username`, read-only, and looks at the role and every role it is a member of (at most 32): the attributes `SUPERUSER`, `CREATEROLE`, `CREATEDB`, `REPLICATION` and `BYPASSRLS`, membership of `pg_write_all_data`, `pg_execute_server_program`, `pg_write_server_files` and `pg_maintain`, and roles it may grant. Then, in every database within `allowed_databases` it may connect to (at most 32): `CREATE` on the database or a schema, ownership of any object of the database or of a shared object (a database, a tablespace; default privileges set for the role are not a finding), `lo_compat_privileges` on, `INSERT`, `UPDATE`, `DELETE`, `TRUNCATE`, `TRIGGER` or `MAINTAIN` on a table, `UPDATE` or `USAGE` on a sequence, `UPDATE` on a large object, `EXECUTE` on a `SECURITY DEFINER` function of another owner outside `pg_catalog` and `information_schema`.

| Status | Meaning |
| --- | --- |
| `none` | No agent credential. |
| `pending` | Set or changed (a change of the resource too), not checked yet. |
| `ok` | Nothing found: agents may connect. |
| `has_write` | Up to five findings in the detail, for example `INSERT on app.public.orders`. |
| `error` | The check failed (login, more than 32 roles or databases, `agent_username is not set`). |

Only `ok` lets agents in; every other status refuses them, even under a custom `permit`. `werbot_gateway_agent_readonly_checks_total{result}` counts the checks by `ok`, `has_write` and `error`; a change of status is audited as `resource.agent_readonly.check`.

### Agent sessions

An agent session logs in as `agent_username` with `default_transaction_read_only=on`, the agent's `statement_timeout` and only the start parameters `application_name`, `client_encoding`, `DateStyle`, `TimeZone`, `IntervalStyle` and `extra_float_digits`. The agent baseline allows `read` queries; anything else is denied unless a command rule for agents allows it or asks for an approval. Its next operation starts only after the previous one is answered. An agent's operation under an `approval` rule waits at most 50 seconds, with the same notice as a person's. Then the gateway refuses it with `ERROR 42501 werbot: approval required <id>: <url>; rerun after approval` (without the `werbot: query denied:` prefix) and drops it, so it never runs from this wait. Run the same text again once it is approved: the rerun reuses the approval for 10 minutes. This applies to every agent session, also one opened with `psql`. A person's query still waits for the whole approval timeout.

An approved `write` of an agent runs on a connection of its own as `username` with the primary credential, one statement, outside a transaction (`approved writes run one statement at a time`, `approved writes run outside a transaction`). The agent's limits ([agents.md](agents.md#limits)) apply per session: past `max_queries` an operation gets `query limit <n> reached`. A result past `max_rows` or `max_result_bytes` is cut: the gateway cancels the query, drops the rest and sends `WARNING 01000 werbot: result truncated at <n> rows` (or `bytes`) and `SELECT <n>`; a cut `COPY … TO STDOUT` ends with the database's `57014`. A cut inside an explicit transaction leaves it failed (`ReadyForQuery` `E`): roll it back. An approved write is limited the same way: a cut cancels it, so the write is rolled back and the agent gets the database's `57014`. With `mask_output` ([policies.md](policies.md#output-masking)) the gateway masks the cells of the rows and the message, detail and hint of errors and notices, notification payloads and fast-path results.

### Health

A health probe connects and sends a startup message without a password. Any answer from the server (an authentication request or an error of class `28`) counts as a live database. The probe times out after 5 seconds and uses the same guarded dialer as sessions.

### Query log

A `postgres` session is recorded as a query log (`recording.format` `querylog`) instead of a terminal recording. Each line is one operation the gateway passed on or refused, written in order. An operation that the gateway did not send whole, because the connection to the database broke or the session ended first, has no line: the database did not run it. A full log buffer (1024 entries of the session, or 1 MiB of long texts in all sessions of the person, see below) slows the session down; lines are never dropped. The hash chain and the integrity check are the same as for terminal recordings.

Replay: `GET /api/recordings/<session_id>.querylog` (`application/x-ndjson`; the header `X-Werbot-Recording-Verified` is `true` or `false`, and `X-Werbot-Recording-End-Unknown` is `true` when the last lines [may be missing](failure-modes.md#end-reasons)). The `.cast` extension on a query log answers 404, and the other way round. The same access rules as for `.cast` apply.

A line is a JSON object; empty fields are left out except `t` and `kind`:

| Key | Meaning |
| --- | --- |
| `t` | Seconds since the gateway logged in to the database for the session, to the microsecond. |
| `kind` | `query`, `parse`, `execute`, `cancel`, `command`, `request`, `stream_start` (the start of a watch or a followed log), `tool_call`, or `file` for an SFTP session ([sftp.md](sftp.md#query-log)). |
| `sql`, `command` | The text. `command` holds it for the kinds `command`, `request`, `stream_start`, `tool_call` and `file`, `sql` for the rest. |
| `db` | Database name. |
| `params` | Bind parameter values (only with `record_params`; an approval holds them regardless, see [Approvals](#approvals)). |
| `statement` | Prepared statement name for `execute` and `parse` (empty for the unnamed statement); the text is in `sql`. |
| `classes`, `tables`, `decision`, `policy_ids` | Result of the policy check: `decision` is `allow` or `deny` (a denied operation never reached the database). |
| `rows`, `bytes` | Rows and data bytes the database returned (`COPY FROM`: bytes sent). |
| `duration_us` | Time until the answer, or until the end of the session when no answer came, in microseconds. |
| `error` | `<SQLSTATE>: <message>` of the database error when the operation failed, for example `22012: division by zero`; `no reply` when the session ended before the reply was complete (see below). |
| `sha256` | `file` only: SHA-256 of a whole file transfer, hex. |
| `method`, `host`, `path`, `query`, `status`, `req_bytes`, `resp_bytes`, `frames_in`, `frames_out`, `body`, `impersonated`, `approval` | `request` (a `site` web application, a Kubernetes cluster) and `stream_start` (a cluster) only: the request and its answer; `impersonated` is a cluster's, `approval` a site's, see [apps.md](apps.md#query-log) and [kubernetes.md](kubernetes-sessions.md#journal). |

In the extended protocol there is one line per statement that reached the database: a successful `Parse` writes none, a failed `Parse` writes a `parse` line, and a failed `Bind` writes an `execute` line. After an error the database skips every message up to the next `Sync`, so the statements it skipped get no line. An error at `Sync` (for example a deferred constraint at the implicit commit) writes an `execute` line with no text and that error. A `Sync` sent during `COPY FROM STDIN` is ignored by the database and gets no line. A fast-path function call is a `query` line with the text `fastpath function <oid>`.

A line with the error `no reply` is an operation the policy allowed and whose session ended (the client left, the session was terminated or timed out, the connection to the database broke) before the gateway had the whole reply. The database may have run the operation or not: check it in the database itself. `rows` and `bytes` count what had arrived until then. A reply the gateway had whole and could not hand to a client that left is no such case: its line is as usual. Of several PostgreSQL or Redis replies that arrive together after the client left, the later ones may still have `no reply`. [Messages, COPY and limits](#messages-copy-and-limits) has the limits of what can wait. The query logs of MySQL, MariaDB, MongoDB, Redis and Elasticsearch use the same text. An Elasticsearch request has its line also when it was not sent whole: a server may start on a request before its end.

For a person without a rule on the operations the gateway classifies a text only for its line. When the session ends, it does so for one more second, so that costly texts do not hold up the end. The lines after that keep their whole text and decision and have the classes `opaque` and `unclassified`, unless the gateway knew the classes of the text. `unclassified` is not a class of its own for rules: it says that `opaque` here means "not looked at".

The lines of all sessions of one person that wait for that may hold 1 MiB together; lines up to 512 bytes do not count. When it is full, the sessions of that person send their next long statement only after an earlier line is written; other people are not affected. A script that opens a session for every few large `INSERT`s therefore runs at the speed of the parser.

The query log stores the text the way the client sent it. With a `client_encoding` other than `UTF8`, text that is not valid UTF-8 appears in the query log with replacement characters, so it can differ from the text the database ran.

`session.queries` counts the accepted lines (cancel lines included). The web UI session page shows the table with filters for kind, decision, text and errors, the first 1000 lines and a button for the rest, and the integrity banner. A query log can hold bind parameter values: turn off `record_params` for resources where parameters carry secrets.

### Metrics

| Metric | Meaning |
| --- | --- |
| `werbot_gateway_query_overhead_seconds{type}` | Time the gateway adds to one operation (histogram). |
| `werbot_gateway_querylog_blocked_total{type}` | Times a session waited for a full query log buffer. |

Budgets and the benchmark: [scaling.md](scaling.md#database-connections).

### Moderated sessions

A session a [session gate](gateway.md#session-gates) governs (moderated sessions):

- **Wait.** The client gets `AuthenticationOk`, then each wait text as a `NOTICE` (`werbot: Waiting for moderator… <url>`); `psql` prints it. The rest of the login follows once the session may start. A client `connect_timeout` counts the wait: leave it unset or longer than the wait, or libpq gives up with `timeout expired`.
- **Refusal.** A refusal, with or without a wait, ends the login with `FATAL 42501 werbot: <text>`; no database login happens.
- **COPY.** `COPY ... TO STDOUT` and `COPY ... FROM STDIN` fail with `ERROR 42501 werbot: COPY is not allowed in this session`, and the session goes on. No `COPY` data reaches the client: an outgoing `COPY` is canceled at the database, so a statement the client sent right after it, before the refusal arrived, may fail with `57014` (canceling statement due to user request). The query log line has `decision` `deny`.
- **Other databases.** Only a PostgreSQL client can be shown a wait. A MySQL, MariaDB or other database connection to a moderated resource is refused with `moderation required: retry when a moderator joins <url>`; connect again once a moderator has joined at that URL.
- **Replication.** MySQL binlog and replica commands and Redis `SYNC` and `PSYNC` stay refused as in every session.

### Masked output

Under an Enterprise output filter (PII masking, [gateway.md](gateway.md#output-filters)) a session gets the restrictions of a moderated one, `COPY` included.

- **Values.** Every reply value passes the filter, after the agent masking; so do the query log lines. A changed value that is not text becomes NULL, except a text-format `bytea` (`\x` hex), which comes back changed; `json` and `jsonb` pass as documents. MySQL works the same way per column.
- **Strict clients.** A NULL in place of a changed value can fail a client that expects a value, for example in a `NOT NULL` column.
- **Failure.** A filter failure ends the session with `pii_filter_failed`; a `redis` session under a filter is refused with `pii_unsupported`.

## MySQL and MariaDB

A resource of type `mysql` lets a user open a normal MySQL or MariaDB connection through a gateway. The gateway holds the database credential and every operation goes through the policy for `mysql.query` and into the query log, as for [PostgreSQL](#postgresql). The test stand runs MySQL 8.4 and MariaDB 11; the `mysql` clients 8.4 and 9.7 and the `mariadb` client 11.8 are tested. This section lists what differs.

### MySQL resource fields

| Field | Meaning |
| --- | --- |
| `host`, `port` | Database address; port `0` or empty means `3306`. |
| `database` | Default database when the client names none, up to 64 bytes. Empty means none. |
| `allowed_databases` | Up to 64 globs (`path.Match`, each 1 to 64 bytes) that limit the databases a client may use: the login, `USE`, `COM_INIT_DB` and every database a text names. `information_schema` is always open. |
| `tls_mode`, `ca_pem` | `verify-full` (default), `verify-ca` or `disable`; `ca_pem` as `ca_pem` of PostgreSQL, required for `verify-ca`. |
| `record_params` | Records the values of prepared statement parameters. On when unset. |
| `username` | Account the gateway logs in as, 1 to 80 bytes, no spaces or control characters. |
| `secret_tables` | Up to 64 globs over `db.table` (each up to 255 bytes). A query that reads a matching table gets `secrets`. A name without a database is matched as `<session database>.<table>`; a table the classifier reports without a schema is matched both as written and as `<session database>.<name>`, so a table whose name holds a dot is covered too (a table of another database read from this session may be marked `secrets` extra). A query with very many or very long names gets `secrets` too: see [Requests with very many names](#requests-with-very-many-names). |
| `agent_username` | Account AI agents log in as, with the [agent credential](agents.md#mysql-and-mariadb-databases). Empty: agents get no access. |

Matching is case sensitive on the spelling in the text. On a server with `lower_case_table_names` 1 or 2 add the other spellings to the globs. The `mysql` schema is always `secrets`.

### MySQL TLS and credentials

- `verify-ca` with the server's `ca.pem` is the way to reach a MySQL server with its auto-generated certificates: their name does not match `host`.
- `disable` sends queries, results and the login in plain text. The database may ask for `mysql_clear_password`, and `caching_sha2_password` fetches the server's RSA key over the same connection: an attacker who changes traffic between the gateway and the database can read the password. Use `disable` only on a network you trust.
- The credential is a `password` or a `client_cert` (needs TLS: `client certificate requires TLS`; the login then sends no password). `mysql_native_password` and `caching_sha2_password` accounts work.
- The health probe never uses TLS: a failed TLS handshake counts toward `max_connect_errors` and the database would block the gateway. It logs in as `werbot_probe` with no password; an access denied, an unusable plugin or `3159` (secure transport required) counts as alive. TLS mistakes show only in sessions, as ERR 1105.

### MySQL connect

```sh
werbot connect --gateway gw.example.com --login alice db
mysql -h 127.0.0.1 -P 3306 --ssl-mode=DISABLED
mariadb -h 127.0.0.1 -P 3306 --skip-ssl
```

The client may use any user name and no password. The gateway greets as `8.4.0-werbot` with `caching_sha2_password`; the `mariadb` client needs its `caching_sha2_password` plugin. The local leg is the SSH channel, so it offers no TLS and no compression. It advertises `CLIENT_MULTI_STATEMENTS`. The client's collation is repeated for the ids 8, 33, 45, 46, 63, 192, 224 and 255; any other is `utf8mb4_general_ci`.

The gateway answers with ERR 1227 (`42000`): `werbot: database <db> is not allowed`, `werbot: query denied: <message>`, `werbot: command <name> is not allowed` (replication and legacy commands). If the database cannot be reached the client gets ERR 1105 `werbot: connection to <resource> failed`; a database error keeps its code and state and adds `: <message>`. Not supported: `LOAD DATA LOCAL` (ERR 1227 `werbot: LOAD DATA LOCAL is not allowed`, the session ends), `COM_CHANGE_USER` (refused, the session ends), replication, the X Protocol (port 33060). A command of 16 777 215 bytes or more ends the session with ERR 1153; a session keeps at most 10 000 prepared statements and 16 MiB of their texts (ERR 1461 `werbot: too many prepared statements`). `COM_FIELD_LIST` is judged as `SHOW COLUMNS`, `COM_PROCESS_KILL` as `KILL CONNECTION`.

### MySQL Ctrl-C and KILL

Ctrl-C in `mysql` opens a new connection that sends `KILL QUERY <id>` with the id of the gateway's login. The gateway turns it into the database thread of that session when the user and the resource are the same and the session is on this gateway instance, and writes a `cancel` line to that session's query log. The new connection is a session of its own. On another instance the `KILL` goes to the database as typed.

After a reply cut at an agent limit the client gets ERR 1317 first, and the gateway's `KILL QUERY` reaches the server (at most 5 s) before the gateway's own follow-up reads of the lexing state and the current database.

A `KILL`, `KILL QUERY` or `KILL CONNECTION` of one id that is the thread of another user's or resource's live session on this gateway is refused (`werbot: query denied: thread belongs to another session`). For people this is best effort: other spellings (`KILL USER`, `KILL QUERY ID`, a comment, `PREPARE`, a stored routine) can reach other threads. All sessions of a resource share one database account: that account's rights are the boundary. A `KILL` is `privilege` for agents, and the agent baseline refuses it.

### MySQL query checks

Every text, prepared statement and execute is decided by the policy for `mysql.query` before it is sent. The request carries `classes` and, in the Cedar context, `db_name`, `tables` and `write_tables` (as written in the text: `db.table`, or `table` without a database; a `USE db` in the text qualifies the tables after it; a database name alone is `db.*`). A text with several statements has the union of their classes. [Command rules](policies.md#command-rules) apply as for PostgreSQL, and so does the fast path of people without query rules.

| Class | Statements |
| --- | --- |
| `read` | `SELECT` and set operations, `SHOW`, `EXPLAIN` without `ANALYZE`, `USE`, `DO`, `SET` of a harmless variable, `BEGIN`/`COMMIT`/`ROLLBACK`/`SAVEPOINT`, `UNLOCK TABLES`; an empty text. |
| `write` | `INSERT`, `UPDATE` and `DELETE` with `WHERE`, `LOAD DATA`, `CREATE` of tables, indexes, views and databases, most `ALTER`, `RENAME TABLE`, `LOCK TABLES`, `ANALYZE`/`OPTIMIZE TABLE`, `SELECT … FOR UPDATE`, `FOR SHARE` and `LOCK IN SHARE MODE`; a call of `get_lock`, `release_lock`, `nextval` or `setval` adds `write` to the classes of its statement (`SELECT GET_LOCK('a', 1)` is `read`, `write`). |
| `destructive` | `DROP`, `TRUNCATE`, `UPDATE` or `DELETE` without `WHERE`, `ALTER TABLE … DROP …`. |
| `privilege` | `GRANT`, `REVOKE`, users and roles, `FLUSH`, `KILL`, `SHUTDOWN`, `SET GLOBAL`/`PERSIST`, `SET` of a protected setting (`max_execution_time`, `max_statement_time`, `sql_safe_updates`, `transaction_isolation`, `tx_isolation`, `transaction_read_only`, `tx_read_only`, `sql_log_bin`) or of a lexing setting to a value the classifier does not follow, `START TRANSACTION READ WRITE`, a hint comment with `SET_VAR` or `MAX_EXECUTION_TIME`. |
| `secrets` | `SHOW GRANTS` and `SHOW CREATE USER` (with `read`), a table of the `mysql` schema (`USE mysql` too), `load_file`, a table in `secret_tables`. |
| `egress` | `SELECT … INTO OUTFILE`, `LOAD DATA INFILE` of a server file, a table with the engine `FEDERATED`, `SPIDER` or `CONNECT` or with `CONNECTION`, `DATA DIRECTORY` or `INDEX DIRECTORY`. |
| `opaque` | Text the classifier cannot judge (see below). |

A `GRANT` or `REVOKE` reports the database it names as `db.*`, `db.table` or `db.routine`; the level `*.*` is also `opaque`.

### Limits of the MySQL classifier

The classifier uses the TiDB parser (MySQL 8 grammar). It never guesses: the result is `opaque` for a parse error (this includes MariaDB syntax the parser does not know), a text over 1 MiB, more than 1000 `JOIN` in one statement (fewer when it joins thousands of tables), `CALL`, `PREPARE`, `EXECUTE`, `XA` and `HANDLER`, and for any function that is not a built-in both MySQL 8.4 and MariaDB 11 have: a stored or loadable function, a name qualified with a database, a built-in of one server only (`uuid_to_bin`, `regexp_like`), a TiDB-only aggregate. A built-in written so the server may read it as a stored function is `opaque` too: a quoted name, a space or comment before `(` (`COUNT (a)`), the `{fn …}` escape. Versioned executable comments (`/*!NNNNN`, `/*T!`, `/*M!`) make the text `opaque` and keep the classes of their content, because a server may read them as plain comments; `mysqldump` output has them. An unversioned `/*! … */` is code. A statement that changes a lexing setting and is not the last of its text makes the whole text `opaque`.

- A text over 4 KiB waits for its turn, one text of a person at a time, so that the texts of one person do not hold up others. A text over 24 KiB that the parser needs much time or memory for has to wait for one of the few places for large texts, which it shares with the PostgreSQL classifier ([Limits of the classifier](#limits-of-the-classifier)). An `INSERT` of ordinary rows does not need one, up to 1 MiB; one of very many short values does (from about 260 KB for a table with a few small columns, from 180 KB when each value is one digit), and so does a query with tens of thousands of columns or tables. A text that gets no place within 10 seconds is `opaque`: beside several persons with large texts this can happen to a dump of a table with small columns, so split such an `INSERT` into statements of up to 200 KB. A text with very many columns or values is always `opaque`: more than about 270,000 columns in a query, or 500,000 values in an `INSERT` (fewer when they are negative or `NULL`), also when it is shorter than 1 MiB. So is a long text of definitions: more than about 250 KB of `ALTER` or `CREATE INDEX` statements, or 500 KB of `CREATE TABLE` statements of tables with two or three columns.
- Names are matched as written: the classifier does not know the session's `lower_case_table_names`.
- A view or routine with `SQL SECURITY DEFINER` runs with its definer's rights: its tables are not in `tables`.
- The classifier lexes as the default `sql_mode` and an ASCII-safe character set. The gateway reads `sql_mode` and `character_set_client` of the database session after login, after `COM_RESET_CONNECTION`, after a text with `sql_mode`, `names`, `character` or `charset`, and after an `opaque` text. While `sql_mode` holds `NO_BACKSLASH_ESCAPES`, `ANSI_QUOTES` (`ANSI`, `ORACLE`, `MSSQL`, `DB2`, `POSTGRESQL` and `MAXDB` include it) or the character set is `big5`, `cp932`, `gbk`, `gb18030` or `sjis`, every operation is `opaque` and, with `allowed_databases`, a text command is refused: `werbot: database check unavailable: unsupported sql_mode or character set`.
- The gateway keeps the session database as the server spells it: after the login, `USE`, `COM_INIT_DB`, a text that may run a `USE` (`EXECUTE`, a prepared `USE`) and an `opaque` text it reads `SELECT DATABASE()` again, because MariaDB dynamic SQL can change the database; names are matched against that spelling.
- That follow-up read (`SELECT DATABASE()`, and the read of `sql_mode` and `character_set_client`) is a statement on the session: it resets `ROW_COUNT()`, `FOUND_ROWS()` and the warnings of the previous statement, so `SHOW WARNINGS` or `SELECT ROW_COUNT()` after such an operation does not see them. In a session with unsafe lexing every operation is `opaque`, so `SELECT DATABASE()` runs after every operation.
- `XA END` and `XA PREPARE` leave the session in a state where the follow-up read fails. The database then counts as unknown, and with `allowed_databases` a text command is refused until a read succeeds again. A failed lexing read (in the XA IDLE state) also marks the session unsafe: every operation is `opaque` until a later lexing read succeeds.
- With `allowed_databases` an `opaque` text is refused too (`werbot: database check unavailable: opaque query`): `mysqldump` output does not run on such a resource.
- A person without query rules and without `allowed_databases` can change the character set through `EXECUTE` of a prepared `SET` or a routine unseen; rules that come mid-session see the old state until the next read.
- A text with very many strings side by side (`'a' 'b'`, no comma between them) is `opaque`: more than 1024 in a text of 1 MiB, more in a shorter one. So is a text whose optimizer hints are long and hold very many brackets.

### MySQL approvals

A query under an `approval` rule is refused at once, because a MySQL client cannot wait: ERR 1227 `werbot: approval required <id>: <url>; rerun after approval`. Run the same text again once it is approved. The rerun is decided again with the approval and reuses it for 10 minutes: the same user (or agent run), resource, database and text. The approval holds the text after a first line `-- database: <db>`. A `COM_STMT_PREPARE` is allowed; the approval is asked at each execute and covers its parameters (a line `-- params: …`, shown even with `record_params` off), so another set of parameters needs a new approval. An execute with long data is refused (`approval with long data is not supported`). `query too long to approve (16384 bytes)` is refused as for PostgreSQL. A MySQL or MariaDB gateway never answers `approval denied`: after a denial the rerun asks for a new approval and answers `approval required` again with the new id, because only a pending or approved request is reused. A prepared-statement approval expires 10 minutes after it is granted, as for PostgreSQL; the next execute then asks again and the client reruns it. A statement prepared while the session lexing was unsafe (see [Limits of the MySQL classifier](#limits-of-the-mysql-classifier)) stays `opaque` at every execute, even after the lexing is safe again.

### MySQL agents, log and metrics

[AI agents](agents.md#mysql-and-mariadb-databases) log in with a second account that a `SHOW GRANTS` check keeps to `SELECT` and `SHOW VIEW`; their session is `READ ONLY`. An agent's write of more than one statement in one text is refused before any approval is asked: `approved writes run one statement at a time`; so is a text the classifier cannot parse. The query log, its replay and the metrics are as for PostgreSQL; the `kind` values are `query`, `parse`, `execute`, `command` and `cancel`, and `statement` is the numeric statement id. A session whose masking or agent limits are on cannot read a row of 16 MiB or more: the reply ends with ERR 1317 `werbot: result truncated at <n> bytes`.

## Not in scope

- A web SQL console: people use their own clients through `werbot connect`, so every query is decided at the gateway.
- Redis Cluster and Redis Sentinel, Microsoft SQL Server, Oracle, ClickHouse and Snowflake. They are not supported as database types; how a target type is added: [connectors.md](connectors.md).
