# Redis

A resource of type `redis` lets a user open a normal Redis connection through a gateway. The gateway holds the credential: the client never sees it, and its own `AUTH` never reaches the database. Every command is decided by the policy for `redis.query` before it is sent and is written to the query log. Sessions, approvals, the query log and the agent credential work as for the SQL types in [databases.md](databases.md); this page lists what is specific to Redis.

## Resource fields

| Field | Meaning |
| --- | --- |
| `host`, `port` | Database address; port `0` or empty means `6379`. |
| `tls_mode` | TLS between the gateway and the database: `verify-full` (default), `verify-ca` or `disable`, as for PostgreSQL ([TLS to the database](databases.md#tls-to-the-database)). |
| `ca_pem` | PEM CA certificates that verify the database, up to 65 536 bytes. Required for `verify-ca`; for `verify-full` empty uses the system roots. |
| `username` | Redis user the gateway logs in as, up to 256 bytes. Empty means the `default` user (the login is `AUTH <password>`). |
| `agent_username` | Redis user AI agents log in as, up to 256 bytes, with the [agent credential](#agent-credential). Empty: agents get no access. |
| `record_values` | Writes the arguments after the key to the query log. On when unset. |

The credential is a `password` (set on the Credentials tab or with `SetCredential`). An empty password sends no `AUTH`: the database decides. The gateway reads the credential for each session and never writes it to errors, logs, audit data or the query log.

Redis is reached as a single server (standalone). Cluster and Sentinel are not supported: the gateway talks to the one address in `host`. The health probe is a TCP connect.

## Connect

```sh
werbot connect --gateway gw.example.com --login alice cache
redis-cli -p 6379
```

`werbot connect` ([connect.md](connect.md)) opens a local port for the resource. Any client works, RESP2 and RESP3 (`redis-cli -2`, `-3`, drivers). The client sends no credential:

- `AUTH` is answered `+OK` by the gateway and is never forwarded; the session is already logged in as `username`.
- `HELLO` is forwarded without every `AUTH <user> <password>` option, in any position and case. A `HELLO` whose `AUTH` has no two values after it is refused: `werbot: HELLO AUTH needs a username and a password`.
- `SELECT` and `HELLO` are waited for before the next command is judged, so every command is decided in the database and protocol the client has selected.

The gateway forwards only the arguments it parsed, as canonical RESP. A command the client sends with non-canonical lengths (a sign, a leading zero, a negative bulk length) or with unbalanced inline quotes is a protocol error: `-ERR Protocol error: …` and the session ends, as Redis does.

## Commands that are not supported

| Command | Answer |
| --- | --- |
| `RESET`, `CLIENT REPLY`, `SCRIPT DEBUG` | `-ERR werbot: <NAME> is not supported` (a command after which the replies no longer match the commands). |
| `REPLCONF`, `SYNC`, `PSYNC` | `-ERR werbot: <NAME> is not supported`: replication tools cannot run through the gateway. |
| `AUTH`, `HELLO`, `SELECT`, `SUBSCRIBE` family, `MONITOR` inside `MULTI` | `-ERR werbot: <NAME> inside MULTI is not supported`; the transaction is aborted. |
| `SELECT`, `HELLO`, `AUTH`, or a command the policy denies, after `SUBSCRIBE` or `MONITOR` | The session ends: after a subscription the database's frames pass through unchanged and the gateway has no slot for its own reply. |

## Query checks

Every command is decided by the policy for `redis.query`. The request carries `classes` and, in the Cedar context, `db_name` (the selected database number); `tables` is empty, because keys are not tables. [Command rules](policies.md#command-rules) apply to commands with the same classes. The text is the command in `redis-cli` form with secrets masked, so a rule matches the name and the arguments.

| Class | Commands |
| --- | --- |
| `read` | Every `@read` command of Redis 8 (`GET`, `HGETALL`, `KEYS`, `SCAN`, `SORT_RO`, `XRANGE`, `EXISTS`, `TTL`, …) and the connection, transaction, pub/sub and introspection commands (`PING`, `ECHO`, `SELECT`, `HELLO`, `MULTI`, `EXEC`, `WATCH`, `SUBSCRIBE`, `INFO`, `TIME`, `CLIENT INFO`, `COMMAND …`). |
| `write` | Every `@write` command (`SET`, `DEL`, `EXPIRE`, `LPUSH`, `HSET`, `ZADD`, `XADD`, `SORT`, …), `PUBLISH` and `SPUBLISH`. |
| `destructive` | `FLUSHALL`, `FLUSHDB`, `SWAPDB`, `TRIMSLOTS` (it deletes the keys of slots). |
| `privilege` | `CONFIG`, `ACL`, `SHUTDOWN`, `MODULE`, `REPLICAOF`, `SLAVEOF`, `MONITOR`, `DEBUG`, `CLIENT KILL`, `CLUSTER`, `LATENCY`, `SLOWLOG`, and the other `@admin` commands (`BGSAVE`, `SAVE`, `CLIENT LIST`, `CLIENT PAUSE`, …). |
| `egress` | `MIGRATE` (it sends keys to another server). |
| `opaque` | Text the classifier cannot judge (see below). |

The class comes from the first two words (`CLIENT KILL` and `CLIENT INFO` differ). The table was built from Redis 8 `COMMAND INFO` and is checked against a live Redis 8 server by `TestCommandTableMatchesRedis8`.

### Limits of the classifier

The result is `opaque` for:

- a script or function: `EVAL`, `EVALSHA`, `EVAL_RO`, `EVALSHA_RO`, `FCALL`, `FCALL_RO`, `FUNCTION`, `SCRIPT`;
- a command the table does not list: a command newer than the table, **every module command** (a name with a dot, such as `JSON.GET` or `FT.SEARCH`) and the vector set commands (`VADD`, `VSIM`, …), which have no dot but are modules;
- a text the gateway cannot split, an empty command, and a command whose arguments are over 1 MiB in all.

`opaque` is a class of its own: a rule on `write` or `destructive` does not match it. List `opaque` in the rule to cover it. Agents are refused `opaque` unless a rule allows it or asks for an approval. A command over 1 MiB is never approved: `query too long to approve (16384 bytes)`.

Secret values are masked in the text, the query log and approvals: the arguments of `AUTH`, the `AUTH` option of `HELLO`, the password in `MIGRATE` (every argument after an `AUTH` or `AUTH2` keyword, so a key that is literally named `AUTH` shows as `[masked]` there too), the rules of `ACL SETUSER` that start with `>`, `<`, `#` or `!`, and the value of a `CONFIG SET` parameter whose name holds `pass` or `auth`.

## Pipelines and transactions

A client may pipeline. The replies come back in the order of the commands: the reply of a refused command (`-ERR werbot: query denied: <message>`) takes the slot of that command. At most 4096 replies are pending; a client past that waits.

In `MULTI` every command is checked. A command that is denied turns the `EXEC` into `DISCARD` and the client gets `-EXECABORT Transaction discarded because of previous errors.`; the denied command itself is answered at once. `SUBSCRIBE`, `PSUBSCRIBE`, `SSUBSCRIBE` and `MONITOR` switch the session to pass-through: the replies and push frames (RESP3) go to the client as they come.

A denied command gets `-ERR werbot: query denied: <message>` (the rule's message, or `not allowed (<classes>)`) and the session goes on. Database errors that start with `werbot:` are shown as `<CODE> database: …` (the error code of the database is kept, for example `-WRONGTYPE database: werbot: …`), so a text with the prefix `werbot:` always comes from the gateway.

## Approvals

A command under an `approval` rule is refused at once because a Redis client cannot wait: `-ERR werbot: approval required <id>: <url>; rerun after approval`. Run the same command again once it is approved. The rerun is decided again and reuses the approval for 10 minutes (same user or agent run, resource, database and text). The approval holds the whole command text with the database number on a first line `-- database: <n>`, secrets masked, so it covers exactly that command. A secret that the text masks (`AUTH`, `ACL SETUSER` rules, `CONFIG SET requirepass`, `MIGRATE … AUTH`) shows as `[masked]` in the approval, so the approval covers any value there. A text over 16 384 bytes is refused: `query too long to approve (16384 bytes)`. Refusals are `approval denied`, `approval timed out` and `approval unavailable, try again later`.

## Limits

- One command is at most 48 MiB, as the client sent it: a larger one gets `-ERR werbot: request exceeds 50331648 bytes` and the session ends. An array has at most 1 048 576 arguments and an inline command at most 64 KiB.
- A reply nests at most 128 levels and a reply line is at most 64 KiB. Larger replies are streamed, never buffered, except when a person's output is masked ([policies.md](policies.md#output-masking)): such a value is buffered and is at most 48 MiB. A larger value is replaced by `-ERR werbot: result exceeds 50331648 bytes`. This differs from PostgreSQL and MySQL, which mask per row.
- A client that has ended its input gets every reply it is owed, however slowly it reads. The session ends once Redis has sent nothing for 5 seconds while the client waits.

## Agent credential

AI agents reach Redis only with a second credential (slot `agent_readonly`) for the user `agent_username`. Create a user that can only read:

```
ACL SETUSER agent on >… ~* -@all +@read +ping
```

The check logs in as the resource's `username` with the primary credential, so that user needs the permission `+acl|getuser` (without it the status is `error`: `ACL GETUSER is not permitted for the primary user`). It reads `ACL GETUSER agent`, then logs in as the agent. The user must be on, its commands must start with `-@all`, and after that it may hold `+@read`, `+<command>` of class `read` and any `-` rule. Anything else (`+@write`, `+set`, `+@all`) and any selector is a finding; the status is `has_write` with the first five findings. Statuses, the 10-minute re-check and the refusal of agents unless the status is `ok` are as in [databases.md](databases.md#agent-credential). Key patterns and channel patterns are not checked. A change of the primary password alone is seen at the next re-check, up to 10 minutes later.

An agent session logs in as `agent_username`. The agent baseline allows `read`; `write`, `destructive`, `privilege`, `egress` and `opaque` are denied unless a command rule allows them or asks for an approval. An approved write runs on a connection of its own as `username`, one command, outside `MULTI` and after no subscription (`approved writes run outside a transaction`), and never for a command that changes the session (`SELECT`, `HELLO`, `MULTI`, `WATCH`, `SUBSCRIBE`, `CLIENT`, … : `approved writes cannot change the session state`). Agent limits ([agents.md](agents.md#limits)): `max_queries` and `max_result_bytes` apply. A reply past `max_result_bytes` is cut: the element that crosses it becomes `-ERR werbot: result exceeds <n> bytes` and every later element a null. `max_rows` and `statement_timeout` are not applied by the gateway for Redis; `db_query` keeps at most 1000 rows unless it asks for more ([agents.md](agents.md#redis-mongodb-and-elasticsearch-databases)). The output of agents is masked by default.

## Query log

A `redis` session is recorded as a query log as in [databases.md](databases.md#query-log). A line has `kind` `command` and `db` with the database number. `command` holds the command name and the first argument (a key); with `record_values` on, the later arguments follow, each cut to 256 bytes with `…`. Secrets are masked. A denied or refused command (including the unsupported ones above, an over-sized request and a protocol error) has `decision` `deny` and the error text. A command that was sent and whose reply never came has the error `no reply`; one that the gateway did not send whole has no line.
