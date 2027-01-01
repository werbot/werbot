# Scaling and high availability

Werbot scales horizontally and runs highly available in the Community edition. This guide covers topology, load balancing, PostgreSQL, recordings, gateway pools, Kubernetes, resources, metrics and a runnable cluster example.

## Topology

- N replicas of `werbot-server server` behind a load balancer.
- One PostgreSQL primary. When a physical replica takes over, the servers go on; a logical replica is another database, and a server that starts on it waits for the [confirmation of the installation](failure-modes.md#confirm-the-installation).
- One `WERBOT_PUBLIC_URL` for all server replicas. After the setup, a replica that starts with another host name or port [waits](failure-modes.md#a-restored-backup-and-a-copy-of-the-database), and the others go on.
- S3-compatible storage for session recordings.
- Gateway pools: several `werbot-server gateway` instances per pool.
- The UI is embedded in `werbot-server server` (default), or it runs on its own host and domain as replicas of `werbot-server web` (`WERBOT_WEB_EMBEDDED=false` on the server, `WERBOT_WEB_API_URL` on `werbot-server web`; see [web.md](web.md)). Set `WERBOT_WEB_URL` on the server to the UI address (links in emails) and `WERBOT_TRUSTED_PROXIES` to the `werbot-server web` address (client IPs in sessions and audit).

All state lives in PostgreSQL:

- Signals between replicas use `LISTEN/NOTIFY`.
- One-time start-up work runs under an advisory lock.
- The River leader schedules periodic jobs and any replica runs them.

Redis and NATS are not needed. The default all-in-one mode (`werbot-server server`, one address for API and UI) is the single-replica case of the same design. The server has no Helm chart; the gateway has one ([gateway-install.md](gateway-install.md#helm)). A one-host example is in [Cluster example](#cluster-example).

## Load balancing

| Port | Balancer | Notes |
| --- | --- | --- |
| `WERBOT_HTTP_ADDR` (UI and API) | L7, any replica | Sticky sessions are not needed: sessions live in PostgreSQL. Health check `GET /readyz`. Put the balancer addresses in `WERBOT_TRUSTED_PROXIES`. |
| `WERBOT_WEB_ADDR` (UI and API through `werbot-server web`, when the UI is separate) | L7, any `werbot-server web` replica | Terminate TLS on the balancer. Health check `GET /readyz` of web (it does not depend on the server). Put the balancer address in `WERBOT_TRUSTED_PROXIES` of web and the web subnet in `WERBOT_TRUSTED_PROXIES` of the server. |
| `WERBOT_GATEWAY_ADDR` (gateway tunnel) | L4 TCP passthrough only | No TLS termination (mTLS ends on the replica) and no PROXY protocol. The external port must equal the port of `WERBOT_GATEWAY_ADDR`, because a gateway dials `https://<host of WERBOT_PUBLIC_URL>:<port of WERBOT_GATEWAY_ADDR>`. Long streams rebalance by themselves: a replica closes a stream after 30 minutes ±20% and the gateway reconnects at once without dropping SSH sessions. |
| `WERBOT_GATEWAY_SSH_ADDR` (SSH to a pool) | L4 with PROXY protocol v2 | HAProxy `send-proxy-v2`, nginx `proxy_protocol on` or AWS NLB proxy protocol v2, plus `WERBOT_GATEWAY_PROXY_PROTOCOL=true` on the instances. Expose the port to the balancer only. Health check `GET /readyz` on `WERBOT_GATEWAY_HTTP_ADDR`. Without a balancer use DNS round-robin: all instances of a pool serve one host key. |
| `WERBOT_GATEWAY_WS_ADDR` (SSH over WebSocket, optional) | L7, any instance of the pool | TLS on the balancer or on the gateway (`WERBOT_GATEWAY_WS_TLS_CERT`, `WERBOT_GATEWAY_WS_TLS_KEY`). Pass `Upgrade` and `Connection` and set `X-Forwarded-For`; put the balancer address in `WERBOT_GATEWAY_TRUSTED_PROXIES`. Health check `GET /readyz` on `WERBOT_GATEWAY_HTTP_ADDR`. See [gateway.md](gateway.md#websocket-input). |

The L4 idle timeout of the balancer must be longer than `WERBOT_GATEWAY_IDLE_TIMEOUT` (default `5m`). The gateway ends idle sessions by itself; a shorter balancer timeout cuts them first and without the `idle_timeout` reason. It must also exceed the `idle_timeout` of a resource, which can be set up to 24 h. The example `nginx.cluster.conf` uses `proxy_timeout 1h`, which covers only resources with `idle_timeout` of 1 h or less; for longer ones raise `proxy_timeout` in the `stream` block (for example `25h`) and reload nginx.

### WebSocket streams

The web terminal and the live view use WebSockets on `/api/terminal` and `/api/sessions/<id>/live` ([web-terminal.md](web-terminal.md)), and the SSH relay uses `/v1/ssh/<pool_id>` ([gateway.md](gateway.md#relay)). The L7 balancer in front of the server (or of `werbot-server web`) must:

- pass `Upgrade` and `Connection` (nginx: `proxy_http_version 1.1;`, `proxy_set_header Upgrade $http_upgrade;`, `proxy_set_header Connection $connection_upgrade;` with `map $http_upgrade $connection_upgrade { default upgrade; '' close; }`);
- keep an idle connection at least 60 seconds: the server pings every browser connection every 30 seconds and drops one that does not answer within 25 seconds (nginx: `proxy_read_timeout 1h;`, as in the example `nginx.cluster.conf`);
- pass request bodies on as they arrive or buffer them; the server gives a client 1 minute for a body and 2 minutes to go on reading an answer ([configuration.md](configuration.md#slow-clients));
- pass `Origin` and the session cookie unchanged. `Origin` must equal the origin of `WERBOT_WEB_URL` (the relay takes a Bearer token and ignores both).

Any replica may take the WebSocket; no sticky sessions are needed.

### Internal listener

When a browser or a relayed SSH client lands on replica A and the gateway holds its tunnel on replica C, A bridges the stream to C over the internal listener.

- `WERBOT_INTERNAL_ADDR` (default `:8444`) is an mTLS-only listener (TLS 1.3, HTTP/2). It accepts only client certificates that the internal CA issued to a registered replica. Keep it on the private network; it needs no balancer.
- `WERBOT_INTERNAL_URL` is the address the other replicas dial. Its host is in the certificate of the listener, and it must resolve and be reachable from every replica. The default is `https://<os hostname>:<port>`. Replicas started by compose `deploy.replicas` report the container id as hostname; it resolves on a user-defined network, so the example works as is. Set the variable explicitly when the hostname does not resolve from the other replicas, and always on Kubernetes: use the pod IP, for example `https://$(POD_IP):8444`.
- With one replica nothing crosses the network, and no replica-to-replica connectivity is needed.
- Each replica holds at most 1000 streams (browser WebSockets, relayed SSH connections and bridges for other replicas), at most 250 of them for one person. Agents use the limit of their sponsor, and a bridge counts for its person too. Each replica counts on its own, so with a balancer that spreads connections one person can hold 250 on each, but no more than 250 through the gateways of one replica. A browser whose own replica is full or holds 250 of its person gets close code `4008`; when only the replica bridging the stream refuses, the browser waits and gets `1011` (`error`) after 10 s.
- PostgreSQL connections do not change: the signals use the existing `LISTEN` connection.

### MCP affinity

Any replica serves the remote MCP endpoint `/mcp` ([mcp-remote.md](mcp-remote.md)). A replica keeps the warm `db_query` sessions of a run in its memory, so hash `/mcp` on the `Authorization` header: one client then stays on one replica and reuses them.

nginx: `hash $http_authorization consistent;` in the `upstream` block of the replicas. The full block, timeouts and what happens when the token changes: [mcp-remote.md](mcp-remote.md#behind-a-reverse-proxy).

Budgets of the L6 load test ([test/load/README.md](../test/load/README.md)); a latency budget is what Werbot adds to a direct connection:

| Operation | Budget |
| --- | --- |
| Database query, repeated text or prepared statement | p50 ≤ 0.1 ms, p99 ≤ 0.5 ms |
| Database query, new text (full parse) | p99 ≤ 2 ms |
| Result stream | No buffering; throughput ≥ 90% of a direct connection (PostgreSQL), of a `tcp` resource to the same database through the same gateway (MySQL, Redis) |
| Database connection | p99 ≤ 30 ms over the database's own handshake; with a `vault://` credential, Vault's answer ≤ 20 ms p99 |
| Tool call through `/mcp`, repeated in the same run | p99 ≤ 10 ms over the tool's own execution, with the hash above |
| Audit export | ≥ 2 000 events per second per sink |

Watch `werbot_gateway_query_overhead_seconds{type}`, `werbot_mcp_tool_overhead_seconds` and `werbot_audit_sink_lag_seconds{sink}` ([Metrics](#metrics)).

The balancer also needs enough file descriptors for the sessions it relays (the example sets `worker_rlimit_nofile 65536` and `ulimits: { nofile: 65536 }`). Werbot has no per-IP limit for unauthenticated SSH connections: limit connections per source IP on the balancer or firewall ([security.md](security.md)).

## PostgreSQL

Connect directly, or through PgBouncer in **session mode** only: transaction and statement mode break `LISTEN` and River.

- Roles and row-level security: [database-roles.md](database-roles.md). A transaction switches its role and sets its organization in the round trip of its `BEGIN`, so row-level security adds no round trip and no connection. The overhead budget is 50 µs at p99 over a plain `BEGIN` (`TestHotPathInOrg`, 5000 pairs, best of 3), measured on our own server with `make bench-hot`. CI has a wider limit: see [development.md](development.md#benchmarks-and-fuzzing).
- Pool size per replica: `pool_max_conns` in `WERBOT_DATABASE_URL`.
- Connection budget: `replicas × (pool_max_conns + 6) ≤ max_connections` (the 6 are the `LISTEN` connection, the start-up work, up to 2 connections that read [organization keys](organization-data.md#keys) and up to 2 for an Enterprise module that stores something while an access request waits for it, such as a new token of Jira). Example: 3 × (20 + 6) = 78 ≤ 100.
- Default and size of the pool: without `pool_max_conns` a replica has as many connections as it has CPUs, and at least 4. Set it to at least 10, and to 20 or more with Enterprise modules that ask a vendor (ITSM, on-call). The Compose files in `deploy/` set 20.
- Calls that wait keep a connection of the pool: an access request while a module asks its ticket system or on-call service (up to about 10 seconds, longer when a token has to be renewed), and a change of a member or an account while others hold its rows. Each replica lets only so many of them run at once, so that a connection is left for the rest, above all for whoever ends an access. The next ones wait without a connection, up to 5 seconds. A change of a member gives up a wait for rows after 4 seconds and lets the next one in; the second step of a removal gives up after half a second when an access request holds the row of the member. A removal, a forced sign-out, a recheck and a SCIM change of a user or a group then try again, up to 8 seconds for each of their steps; every other call is refused. A change of a group that has begun may go on for up to a minute; one of 5000 people that gives them a role takes 1 to 2 seconds with the database on the same machine. Until it ends, other changes of groups of the organization wait on that replica. In its last part, for 5000 people less than a second, it holds the people it adds and those who are an admin or become one: a removal of somebody it adds, and a change or a new session of one of these admins, wait until it ends on every replica, and so does a change of another member that comes after one of them. Who waits too long is refused. Other changes of members go on. A change of a group takes one place in the lock table of PostgreSQL for each person in it who is an admin or becomes one: raise `max_locks_per_transaction` when several groups with thousands of admins change at once. A removal and a disabling by SCIM close the access in a short first step, so the person is out also when the second step has to be sent again. The refusal is `Unavailable` with "try again later", as for every call of the API that the database made wait too long, a revoked grant or a session to end included; it is an HTTP 503 with `Retry-After`, also from SCIM and Shared Signals, and a recheck or a report runs again later by itself. Ending a support access never waits for them.

  | Calls at once in a replica | Pool of 4 | 10 | 20 | 64 | For one |
  | --- | --- | --- | --- | --- | --- |
  | Access requests where a module takes part | 1 | 2 | 5 | 16 | organization: half of them, at least 1 |
  | Break-glass requests where a module takes part | 1 | 1 | 2 | 8 | person: 1, organization: half of them, at least 1 |
  | Changes of members and accounts: removal, role, SCIM users, Shared Signals, rechecks of identity providers, disabling of inactive members by a report, deletion of an account | 1 | 2 | 4 | 12 | organization, or person for an account: 1 |
  | Changes of SCIM groups | 1 | 1 | 2 | 6 | organization: 1 |
  | What a gateway asks before a session: the sign-in of a person, and the resource and its credential for a start | 2 | 2 | 4 | 12 | person: a quarter, organization: half of them, at least 1 |
  | Connections left for everything else | 0 | 2 | 3 | 10 | |

  Sign-ins and starts of sessions wait for nobody else in their place, so it is free again after a few queries. With a pool of 4 the shares add up to more than the pool, and these calls take turns with everything else on the last connection. There is none while an access request, a break-glass request, a change of a member and one of a group all wait: until one of them ends, sign-ins wait and `/readyz` answers 503. A person who starts many sessions at once, or a scan with many keys, waits in the own share, and others go on. An agent counts for its sponsor. All keys that a replica does not know count as one person of their organization; a key is known after its first sign-in there. Sign-ins from different addresses (IPv6: different /64 networks) take turns, so many sign-ins from one address hold up only those who share the address. Behind a balancer without the PROXY protocol all have one address, so turn it on. Who waits longer than 5 seconds is told that the gateway is not ready and to try again later; nothing is reported as a denial, and it does not count toward the pause of an agent. The starts themselves need connections of the last row: 2 at once for a person in an organization, 4 in all organizations.

  New requests for [support access](support-access.md) and the decisions of owners about them are not in the table. They run one at a time for each organization in a replica, for up to 2 seconds in the database, and the next ones wait without a connection for up to 5 seconds. The sign-ins of one person through the identity providers of one organization do the same. Ending an access waits for none of them, and taking the right of an instance admin away only for those that are running.

  Break-glass requests do not wait for other access requests. Where no module takes part, access requests have no limit of this kind. With a pool of 4 a vendor or a directory that does not answer to one organization holds up the calls of the same kind of all others; from 10 on one organization leaves room, for break-glass requests from 16 on. As many such organizations as the table has places fill them: with a pool of 10 two of them. A change of a member then still gets its turn, as those before it give their places back: with a pool of 10 and changes that hang in eight other organizations, a removal waited about 3 seconds. A transaction opened by hand in the database that locks members of four or more organizations and does not end can still make the server refuse a removal elsewhere as busy: end that transaction and repeat the removal.
- Jobs that wait for a system outside keep a connection as well and are not in the table: `itsm.sync` (2 at once in a replica, and for each a second one for a moment) and the audit export (4, next point). With a pool of 4 or 10 they can take all that the table leaves: set 20 or more where audit export and ITSM run.
- Audit export: the `export` queue runs 4 workers per replica (shared by the export of sinks and the query log ingest of recordings in the storage of the installation), and an export job holds one pool connection while it delivers (up to 15 s per batch for the core kinds, up to the kind's timeout for a module kind). A module kind that waits for the SIEM's acknowledgement (Splunk HEC with indexer acknowledgement) holds its worker and connection for that wait, up to 5 minutes 30 seconds, so a few slow SIEM sinks can fill the queue of a replica. Count these 4 connections in `pool_max_conns` and set it to at least 10 per replica. Each sink has one executor across all replicas ([audit-export.md](audit-export.md#delivery-guarantees)).
- Policy snapshots: a replica makes one build of the snapshots of an organization at a time. When a build takes longer than 5 seconds, the next one starts beside it, never a third. A gateway that connects gets its own build. A deleted binding, a changed rule or team, a revoked grant and a new lock reach the gateways with the first build that starts after the change: after at most about 5 seconds and one build. Until then the gateways decide by the old policy, also for new sessions. In a very large organization this can take more than 10 seconds. Disabling a person and terminating a session do not wait for a snapshot.

  A build that needs longer than 10 seconds is cut and started again. As long as every build is cut, changes do not arrive at some or all gateways, and a gateway that connects gets no policy. The server log then has the line `tunnel: build snapshot, cut at the time limit` with the organization (`org_id`) and the time that the build ran (`ran`), and `werbot_snapshot_builds_cut_total` grows ([Metrics](#metrics)). A build reads the organization from PostgreSQL, so a faster or less loaded database helps. An Enterprise module whose [snapshot part](gateway.md#enterprise-modules) is slow delays the build too.
- Recordings: the `recordings` queue runs 2 workers per replica for `recording.retention` and for `recording.lock` of recordings in the storage of the installation, up to 9 minutes for each job when buckets are slow. Two slow lock jobs can delay the daily retention, and the retention can delay a lock.
- Locks in own buckets: the `recordings_own` queue runs 4 workers per replica for `recording.lock` of recordings in the [own bucket](organization-data.md#own-recording-bucket) of an organization. An organization has at most 2 of them; its next lock is tried again after 5 seconds. So a slow bucket holds up only its own organization, and two of them can delay the locks of all recordings in own buckets, but not those in the storage of the installation or the retention.
- Replays: a replica plays 8 recordings of the storage of the installation at once, at most 4 of them for one organization. The next replay waits up to 5 seconds for a place, then it gets `503`, `replay busy, try again` and `Retry-After: 5`. Recordings in own buckets have 4 more places, of which an organization has one; the next replay waits in the same way. So a slow bucket holds up only its own organization, and four of them hold up all recordings in own buckets.
- Query logs in own buckets: the `querylog_own` queue runs 2 workers per replica for `querylog.ingest` of recordings in the [own bucket](organization-data.md#own-recording-bucket) of an organization. A bucket that does not answer holds a worker for 5 s per request, so query logs of other organizations with an own bucket can come later. Those of recordings in the storage of the installation and the audit export do not wait for it.
- Exports of organizations: the job `orglife.export` runs in the `org_export` queue with 1 worker per replica and, when the organization has an [own bucket](organization-data.md#own-recording-bucket), in `org_export_own` with 2. An attempt may take up to 6 hours, then the export fails. It also fails when it gets neither 6 MiB nor 100 recordings nor 1,000 chunks done in 10 minutes, counted from the first recording, so a bucket that hardly answers has a worker for 10 minutes; one that is only a little faster can have it for the 6 hours. A failed attempt is made again after 1 minute, 10 minutes, 1 hour and 3 hours, always from the beginning. An export that ready ones refuse because their data key is lost is not tried again. A replica that stops gives its exports back, and another one starts them again. After a crash an export starts again 6 hours and 10 minutes after the attempt began, plus the pause that follows this attempt (1 minute to 3 hours). After a crash in the last attempt it does not start again, and the export ends as failed. The hourly job `orglife.purge` in the `maintenance` queue deletes old exports; for those in an own bucket it queues `orglife.purge_own` in `org_export_own`, which can hold one of the two workers for up to 9 minutes an hour for each organization while its bucket is slow. An export holds one pool connection while it reads a table, a day of events or the data about a recording, and none while it moves chunks. It uses up to 32 MiB of memory for the upload and up to 4 MiB for the recording it reads, 8 chunks at once over 8 connections to the storage. It also needs disk space, and without a bucket for recordings a lot of it: [Disk space for exports](#disk-space-for-exports).
- Long write transactions anywhere on the PostgreSQL cluster delay audit export; set `idle_in_transaction_session_timeout` above the longest sink delivery (5 minutes 30 seconds for Splunk HEC with acknowledgement; for example `10min`) ([audit-export.md](audit-export.md#delivery-guarantees)).
- Retention by plan ([usage.md](usage.md#retention-by-plan)) deletes one UTC day of one organization in a transaction. A day that needs more than `statement_timeout`, about 7 million query events of one organization on our test machine with 30 s, is rolled back in every run and stays; the server logs `audit retention: organization skipped`. The run stops there for the organization, so that day and the later ones stay; only when it is a day of query events do audit events still go, one day a run. `statement_timeout` above 1 minute does not help: one turn of the job for an organization ends after 1 minute.
- `statement_timeout` defaults to `30s`; override it in the URL. An exhausted pool answers `Unavailable` instead of hanging. `jit` defaults to `off`.
- High availability is the operator's job (Patroni, CloudNativePG). A failover needs no Werbot restart, when `WERBOT_DATABASE_URL` reaches the new primary: name every host, `postgres://…@db1:5432,db2:5432/werbot?target_session_attrs=read-write&connect_timeout=3`, or an address that moves with the primary. `connect_timeout` limits what a host that is gone costs each new connection. On our test stand with a streaming standby, new sessions, changes of access and locks worked about 10 seconds after the promotion when the old primary had stopped, and about 15 seconds after it when the old primary had vanished from the network 13 seconds before. A server replica on Linux gives up a connection to a host that does not answer after about 25 seconds, so allow 30 seconds with `connect_timeout` as above; on macOS a request that was sent already can wait longer. Two cases need something outside Werbot: a PostgreSQL that hangs on a host that still answers, which monitoring or the failover tool must find, and a proxy or PgBouncer in between, which must itself close its connections to a primary that is gone. What waits until then is in [failure-modes.md](failure-modes.md#failure-matrix) under `Primary of PostgreSQL is replaced by a standby`.
- Read replicas are not used.

## Database connections

The `postgres` connector opens one database connection per session and keeps no pool between sessions. The proxy parses message headers only and copies `DataRow` and `CopyData` through. Budgets for a simple or prepared query added by the gateway (best of 3 runs, 5000 measured operations after 200 warm-up): p50 at most 100 µs, p99 at most 500 µs. A streamed result keeps at least 0.9 of the direct throughput. Connect adds at most 30 ms at p99. Check them on a database next to the gateway with `make bench-hot`. The metrics are in [databases.md](databases.md#metrics).

Query checks ([databases.md](databases.md#query-checks)) keep the same budgets for a repeated text or a prepared execute; a new text adds at most 2 ms at p99. The SQL parser is libpg_query compiled to WebAssembly and costs memory: about 290 MiB of RSS once warmed up, and up to about 700 MiB after large queries (WebAssembly memory is never given back). It warms up lazily, in the background, when the policy snapshot first holds a resource of a type with queries; until it is ready every query is `opaque` (agents are refused, people with query rules get `opaque`). A gateway without database resources never loads it, and neither does a server until a `TestCommand` with SQL. Size the memory limit of database gateways for it, and set `GOMEMLIMIT` from that limit.

A text that would take the parser more than about 35 ms goes to a second form of it, which can be stopped but is about five times slower. It is compiled at the first such text (one to two seconds, about 20 MiB kept). Each text it parses may take up to 128 MiB, which `GOMEMLIMIT` does not count: leave room for that between `GOMEMLIMIT` and the memory limit. All of them together get an eighth of `GOMEMLIMIT`, 256 MiB when it is not set, but one always runs: with less than 2 GiB there is one at a time, with 4 GiB or more up to four, on at most half of the CPUs. A large statement that finds them all taken waits, and is `opaque` after 10 seconds; an `INSERT` of ordinary rows does not need one. Texts over 24 KiB of the `mysql` connector take the same places, unless they are as cheap as an `INSERT` of ordinary rows. Their parser runs on the Go heap, which `GOMEMLIMIT` counts: a text that needs no such place takes up to about 30 MiB there, and there are at most half as many at a time as CPUs; the most a text was seen to take in such a place is about 170 MiB.

The `redis`, `mongodb` and `elasticsearch` connectors keep the same budgets (a Redis pipeline adds at most 0.5 ms at p99 per command). Their streamed reply is measured against a real database, the stand of `make e2e-databases`. For `redis` and `mongodb` the streamed reply keeps at least 0.9 of the throughput of a minimal relay in the same run (a test-only relay that shares no gateway code: one plain copy per direction, no splice), not of the direct throughput: on a host whose CPU bounds the direct read, no relay hop that copies the reply reaches 0.9 of direct. The test logs direct, relay and gateway throughput. A `redis` or `mongodb` session reads its database replies ahead on a goroutine of its own into at most 4 buffers of 64 KiB (256 KiB per session), so a database read overlaps the write of the reply to the client. Their gateway memory per session is bounded by the largest request they buffer: a Redis command is at most 48 MiB (up to about 2 to 4 times that while it is read and copied), a MongoDB message at most 48 MiB (about twice that while a compressed one is inflated) and an Elasticsearch request body at most 48 MiB. A masked reply of a person is buffered too: a Redis value or an Elasticsearch reply up to 48 MiB. Size the memory limit of database gateways for several such sessions at once, see [redis.md](redis.md#limits), [mongodb.md](mongodb.md#frames-and-limits) and [elasticsearch.md](elasticsearch.md#limits).

The `mysql` connector also opens one database connection per session and relays reply packets without assembling them. It keeps the same budgets for a person with query rules, an agent session and a prepared execute: p50 at most 100 µs and p99 at most 500 µs added; a new text adds at most 2 ms at p99; a streamed result keeps at least 0.9 of the throughput of a minimal relay to the same server in the same run (Linux only); connect adds at most 30 ms at p99. On a development machine with the in-process test server the measured additions are about 50 to 70 µs at p50, 60 to 110 µs at p99 for a new text, and 0.4 to 0.8 ms at p99 for connect. The classifier adds p99 of about 90 µs for a corpus text. `make bench-hot` runs these checks too ([databases.md](databases.md#mysql-query-checks)).

## API requests

The server bounds how many API requests it takes and, where organizations have plans, how long a query of one may take. Both hold for the Connect methods (`/werbot.v1.…`, `/werbot.ee.v1.…`) and for `/api/…`.

| Requests | Limit | Where it comes from |
| --- | --- | --- |
| With a session or a token | `api_rate` requests per minute for the whole organization | The plan of the organization. Without plans, as in every installation that is not a cloud, there is none. |
| Without one, Connect methods only | 1200 per minute for an IPv4 address or an IPv6 /64 | Fixed, in every installation. |

- A refused request gets `429` with `Retry-After` in seconds. Connect clients see `resource_exhausted` and `too many requests`. The allowance is a token bucket: it holds one minute of requests and fills evenly.
- What ends an access, signs out or switches the organization, the lists of sessions, of agent runs and of the own organizations, and all methods of an instance admin have a second bucket. Every person has one of the same size, and agents cannot use it. So an owner can still find and stop an agent in a loop that has used up the first one, whatever other members do.
- **The limits are approximate.** Each replica counts in its own memory, so with N replicas an organization or an address gets up to N times the limit, depending on how the balancer spreads the requests. A restart begins with full buckets. A replica keeps at most 100,000 buckets; above that, new addresses share one until others are full again.
- **Not counted:** SCIM and the webhooks of modules (`/api/ee/…` without a session), the remote MCP endpoint `/mcp`, the SSH relay `/v1/ssh/…`, `/oauth/…`, `/saml/…`, health checks and the web UI files. The first four have limits of their own. An open terminal or live view counts once, when it opens.
- **Set `WERBOT_TRUSTED_PROXIES` behind a proxy or a balancer.** Without it all visitors have the one address of the proxy and share 1200 requests per minute, sign-ins included ([configuration.md](configuration.md#behind-a-reverse-proxy)).
- The session is read from the database before the request is counted, so the limit does not save that query. Against a flood use the balancer.
- `statement_timeout_ms` of the plan ends a statement of an API request that takes longer. It only shortens: a lower `statement_timeout` of the connection stays. The answer is `unavailable` with `busy, try again later`, and the log says `rpc given up, a statement took longer than its limit`. Background jobs, exports, reports, reads in one read-only snapshot such as the usage page, work outside one organization, gateways, SCIM and `/mcp` keep their own times.

## Session recordings

The file system (`WERBOT_DATA_DIR/recordings`, used while `WERBOT_RECORDINGS_S3_BUCKET` is empty) is for one server replica or a ReadWriteMany volume. With more than one replica use S3-compatible storage (AWS S3, R2, SeaweedFS) through `WERBOT_RECORDINGS_S3_*`. Otherwise chunks of one session land on different nodes and `Verify` reports `chunk_missing`. Before you change from one bucket or directory to another, copy the objects there and read [configuration.md](configuration.md#session-recordings).

An unreachable S3 does not drop sessions at once: chunks wait in the gateway spool and upload later. A session with 64 MiB unsent ends ([long transfers](gateway.md#long-transfers)).

The access key of the bucket needs `s3:PutObject`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:DeleteObject`, `s3:DeleteObjectVersion`, `s3:ListBucket`, `s3:ListBucketVersions`, `s3:GetBucketVersioning`, `s3:GetBucketObjectLockConfiguration`, `s3:GetObjectRetention`, `s3:GetObjectLegalHold` and `s3:AbortMultipartUpload`. Without the lock configuration no organization can be deleted, and without the listings no [purge](organization-data.md#delete-the-organization) begins. WORM rules of Werbot Enterprise need [more](https://docs.werbot.com/enterprise/worm/). Name the storage the same way on every server: same endpoint and bucket, or the same directory.

Cloudflare R2 has no S3 Object Lock, no legal holds and no versions. Werbot reads and deletes an object there by its key. An object that someone replaced in the bucket fails the check of the recording, but the original is gone. WORM rules and legal holds in the bucket need another storage. Set no bucket lock rules of R2: they also refuse to overwrite an object, and Werbot cannot tell them from a missing permission.

A default retention of the bucket must be a retention period in days or years. Werbot does not support a default event hold of AWS S3: it does not see it, and an object under such a hold cannot be deleted before somebody releases the hold and its duration has passed after that.

Every object is written with `Content-MD5` (`internal/session/recstore/s3.go:91`). Finishing a recording writes its signed manifest as the object `manifest.json` beside its chunks (`internal/session/recording.go:20`, [object keys](organization-data.md#session-recordings)) and keeps the version id S3 returns for every chunk and the manifest; replay, `Verify` and query logs read exactly those versions, so in a bucket with versions a newer object under the same key is never read.

On a versioned bucket (S3 Object Lock needs one; [Werbot Enterprise](enterprise.md) WORM recordings lock the objects) storage grows with versions. Retention deletes the exact versions of a recording. A chunk that a gateway re-sent after a rollback, and recordings written before this release, are deleted by key: that adds a delete marker and leaves the old version noncurrent. Add a lifecycle rule that expires noncurrent versions; Object Lock still keeps a locked version until its retention date. Add another one that aborts incomplete multipart uploads after 7 days (`AbortIncompleteMultipartUpload`), to every bucket, with or without versions: an export of an organization is uploaded in parts, and a server that is killed leaves the parts of an unfinished upload in the bucket, where they are not listed as objects but cost storage. Keep the organization's recording retention at or above the bucket's default retention: a recording whose versions are only partly unlocked loses its unlocked chunks and keeps its row, and replays fail until the rest can be deleted too.

### Disk space for exports

An [export of an organization](organization-data.md#export) is one archive with its tables, its events and all its recordings, about as large as the recordings themselves. Owners start exports themselves, one in 24 hours for each organization; after one that failed with `disk_full` the next is possible an hour after its start.

| Where | How much |
|---|---|
| `WERBOT_DATA_DIR`, on the server that makes the export | The largest table, month of events or recording of the organization, uncompressed, for each export that runs at the same time. The file has no name and is gone when the server ends, however it ends. |
| `WERBOT_DATA_DIR/recordings`, only while `WERBOT_RECORDINGS_S3_BUCKET` is empty and new recordings of the organization go to the storage of the installation. That is so without an own bucket, and with one that its plan does not allow any more | Up to three archives for each organization: two that are ready (the newest one, and one that skipped fewer recordings) and the one that is being written. Each change of its data key, after the old one was lost, adds up to two more for 7 days at most: a new export does not replace those of another key. |

A new export that is ready replaces the older ones of the same data key, and the job `orglife.purge` deletes their files, normally at once. When that job runs already or the server stops, the next hourly run deletes them, so there can be one more archive until then. In a bucket of the installation with a default retention (Object Lock) a replaced archive stays until its lock ends, so daily exports pile up.

Without a bucket, plan for free space of three times the recordings of an organization (five times in the 7 days after its data key was replaced), and add this up for all organizations that make exports. Use S3-compatible storage (`WERBOT_RECORDINGS_S3_*`) for more than a small installation: then the archives need no disk of the server.

When the disk is full, the export ends at its first attempt with the code `disk_full`. Its temporary file and the unfinished archive are deleted at once, older exports stay, and the server logs `the disk of this server is full` with the data directory and the file. While a disk that also holds recordings is full, new chunks of all organizations are refused and wait at the gateways, so alert on free space. A bucket without space gives its own code, for example `InsufficientStorage`, and the export is tried again as after any other error of a bucket.

A server that crashes while it writes an archive into `WERBOT_DATA_DIR/recordings` leaves the unfinished file, `orgs/<organization id>/exports/<export id>/.<random id>.tmp`. The next attempt deletes it, 6 hours and 10 minutes after the last one began plus the pause; without another attempt the hourly purge does, after the same 6 hours and 10 minutes. If you need the space earlier, delete the file yourself while no server writes to it.

A download that runs while its archive is deleted ends whole on a local disk. On a shared volume such as NFS, when another server deletes the file, and from a bucket, it can break off with an error. A client never gets a short file without an error.

## Gateway pools

A pool is a name in the UI and the `gateway_id` of a resource; its processes are instances.

- Instances join with the reusable token of the pool (limits and handling: [security.md](security.md#gateway-join-tokens)). For autoscaling set `max_uses` to the number of instances and a short lifetime, keep the token in the orchestrator secret store and revoke it after the rollout.
- Remove a retired instance with Delete instance (its sessions end, then its tunnel closes: [gateway.md](gateway.md#what-a-removal-does)). Instances whose certificate expired more than 24 h ago and tokens that expired more than 7 days ago are deleted automatically.
- The pool has one SSH host key for all instances.
- Pool connectors are the intersection of the connectors of its online instances; that is how specialised pools work ([connectors.md](connectors.md)).
- The embedded gateway (`server --with-gateway`) needs no join token from you: [gateway.md](gateway.md#embedded-gateway).
- Steps in the UI: [gateway.md](gateway.md#enroll-a-gateway). Threats: [security.md](security.md#gateway-join-tokens).

## Kubernetes

- **web:** a `Deployment` without PVC and secrets. `readinessProbe` `httpGet /readyz` and `livenessProbe` `httpGet /healthz` on the port of `WERBOT_WEB_ADDR`.
- **server:** a `Deployment`. It writes the temporary files of [exports](organization-data.md#export) to `WERBOT_DATA_DIR`, also when recordings go to S3. With a read-only root file system mount an `emptyDir` there, with room for the largest table, month of events or recording of an organization for each of up to 3 exports at a time, and another one at `/tmp` for the temporary files of replays. Without a writable directory every export fails with the code `failed` after more than 4 hours of tries. `readinessProbe` `httpGet /readyz` and `livenessProbe` `httpGet /healthz` on the port of `WERBOT_HTTP_ADDR` (liveness does not ping the database, so a PostgreSQL failover does not restart pods). Use `lifecycle.preStop.sleep.seconds: 10` (Kubernetes 1.30 or newer; the distroless image has no shell, so `exec: sleep` does not work) so the endpoint leaves the balancer first, and `terminationGracePeriodSeconds: 50` (preStop 10 s + relay 13 s + HTTP shutdown 10 s + River 10 s + margin).
- **gateway:** the [chart](gateway-install.md#helm), or a `StatefulSet` of your own with `volumeClaimTemplates` on `WERBOT_GATEWAY_DATA_DIR` (instance identity, pool host key, recording spool). Without a PVC a restart loses unsent chunks: that recording fails `Verify` and the UI shows it. A recreated pod with the same PVC does not spend a token. Set `WERBOT_GATEWAY_HTTP_ADDR` and use `readinessProbe` `httpGet /readyz` on it, with the same `preStop`. `terminationGracePeriodSeconds` must be at least 10 (preStop) + `WERBOT_GATEWAY_DRAIN_TIMEOUT` + 20, plus a margin (70 with the default `30s`).
- **Services:** SSH is a `LoadBalancer` with L4 and PROXY protocol; the server tunnel is L4 without it. A pool reached through the [relay](gateway.md#relay) needs no Service.

## Resources

- CPU: give each server replica at least one CPU. With less, a sign-in can sometimes be answered `busy, try again later` (503 with `Retry-After`; through a redirect provider the sign-in page says that the server is busy) and has to be repeated: password hashing needs the CPU that the other sign-ins wait for.
- `GOMEMLIMIT`: 90% of the container memory limit (a 1 GiB limit gives `920MiB`), except a 2 GiB limit, where set `1400MiB`, not 90% (`1843MiB`). `GOMEMLIMIT` bounds the memory of the Go process, not the socket buffers of the kernel, which count in the container too: plan 180 to 340 MiB for them on a busy gateway (measured). A lower `GOMEMLIMIT` does not make them smaller. Give a gateway with many busy users 2 GiB or more; 1 GiB was too small for them in the load test. At 2 GiB with `1400MiB` the memory that the kernel cannot reclaim peaks at about 1,700 MiB under full load, and the reserve below the limit is about 130 to 150 MiB; raise the container further for more reserve.
- Open files: `ulimit -n` at least 4 × `WERBOT_GATEWAY_MAX_SESSIONS` (default 10000, so 40000) plus 32 × the expected UDP sessions (up to 32 sockets per UDP session). Go raises the soft limit to the hard limit, so the hard limit matters: compose `ulimits: { nofile: 65536 }`, systemd `LimitNOFILE=65536`.
- A gateway process divides `GOMEMLIMIT` into shares:

  | `GOMEMLIMIT` | Unread SSH input (1/4) | Cluster commands (3/8) | Everything else (3/8) | Commands, SPDY | Commands, WebSocket |
  | --- | --- | --- | --- | --- | --- |
  | not set, counts as 1 GiB | 256 MiB | 384 MiB | 384 MiB | 83 | 141 |
  | `450MiB` | 112 MiB | 168 MiB | 168 MiB | 36 | 62 |
  | `700MiB` | 175 MiB | 262 MiB | 262 MiB | 57 | 96 |
  | `920MiB` (90% of 1 GiB) | 230 MiB | 345 MiB | 345 MiB | 75 | 127 |
  | `1600MiB` | 400 MiB | 600 MiB | 600 MiB | 137 | 232 |
  | `1400MiB` (set this at 2 GiB) | 350 MiB | 525 MiB | 525 MiB | 115 | 195 |
  | `1843MiB` (90% of 2 GiB; too high, see the note above) | 460 MiB | 691 MiB | 691 MiB | 163 | 277 |

  The table says how the memory is divided, not that a machine of that size is enough.

  - Unread SSH input is what clients sent and the gateway has not passed on yet, for all connections together (see below).
  - Cluster commands are `exec`, `attach`, and `cp`, which is an `exec`. A quarter of their share, at most 128 MiB, is for data that waits unread. The rest is for the commands, each counted with 3.4 MiB (SPDY client) or 2 MiB (WebSocket client, the default of `kubectl`). The last two columns give how many commands of one kind alone fit, calculated from the measured cost of one command. A command over [`werbot connect`](kubernetes.md#werbot-connect) counts the same; the input of its SSH channel is in the first share. A command over the limit is refused with `werbot: too many commands run on this gateway, try again later`; other sessions and API requests go on. The log line of a refusal names the user with most commands. There is no quota for a person. A command that waits for an approval counts too. `port-forward` does not count. It takes less than 0.4 MiB while its data flows.
  - Everything else is the process itself with its sessions and connections. The number of open SSH connections has no limit of its own: a gateway that many clients reach at once, or that sees thousands of short connections within minutes, needs more memory than 1 GiB. The process alone takes about 200 MB: below about 510 MiB (calculated) that fits only as long as the other two shares are not full.
  - The [relay](gateway.md#relay) is not in the table. The gateway keeps at most 1 MiB for each stream of the relay that waits. A server replica relays up to 1000 streams, so that is up to 1000 MiB when all of them go to one gateway, and several replicas add up. An upload through the relay carries at most this 1 MiB for each round trip between server and gateway: about 52 MB/s at 20 ms, 10.5 MB/s at 100 ms and 5.2 MB/s at 200 ms (calculated). All channels of an SSH connection share it.

- Without `GOMEMLIMIT` the Go runtime lets the heap grow to about twice of what is in use before it collects, so the process can take twice the shares above. Set it also on a server that runs only the gateway, and leave room for the socket buffers and the system; in a systemd unit that is for example `Environment=GOMEMLIMIT=1600MiB`. Keep it at 450 MiB or more. A gateway that also checks database queries needs the memory of the SQL parser on top ([Database connections](#database-connections)).
- Data of a command that the other side does not read waits in the gateway: at most 1 MiB for a command (512 KiB with a WebSocket client) and 32 MiB for a session. Each SPDY side has 160 KiB of its own; beyond that all commands share the part above. A side without room waits and loses nothing: it goes on when its data is read, and ends with the idle timeout. A session with neither an idle timeout nor a maximum duration keeps such a command.
- Output that a client asked for and does not read waits in the gateway, in the Go process or in the socket buffers of the kernel. One such session held at most (measured):

  | Session | Go memory | Socket buffers |
  | --- | --- | --- |
  | Command over SSH with a large output | 2.7 MiB | almost nothing |
  | PostgreSQL query with a large result | under 1 MiB | 4.5 MiB |
  | Download through `ssh -L` | under 1 MiB | 1.9 MiB |

  Set `WERBOT_GATEWAY_MAX_SESSIONS_PER_USER` by the memory of the container:

  | Container memory | `GOMEMLIMIT` | Sessions of one user |
  | --- | --- | --- |
  | 1 GiB | `920MiB` | 100 |
  | 2 GiB | `1400MiB` | 300 |
  | 4 GiB or more | 90% of it | 500 (the default) |

  These numbers rest on measurements with one user at the limit, one kind of session at a time, whose output is not read, and no other users at work. A gateway where several users do this at once needs more memory.

  The limit counts open sessions. Plan memory of its own for two things it does not count:

  - Requests inside one session of a cluster: about 5 MiB for each open log stream (`kubectl logs -f`) that is not read.
  - Connections to a target that does not take the data sent to it. The kernel keeps up to about 4 MiB for each of them, and for some minutes after the gateway has closed it.
- The kernel lets the socket buffers of one connection grow to 6 MiB received and 4 MiB to be sent (the usual maximum on Linux). A lower maximum saves memory and slows connections with a long round trip. It is off by default. For compose, in the service `gateway`:

  ```yaml
  sysctls:
    net.ipv4.tcp_rmem: 4096 131072 1048576
    net.ipv4.tcp_wmem: 4096 16384 1048576
  ```

  With this maximum of 1 MiB, a download through `ssh -L` that nobody read held 0.6 MiB in socket buffers instead of 1.2 MiB. One transfer through `ssh -L` (measured, the client and the target had the same maximum):

  | Round trip | Download, default | Download, 1 MiB | Upload, default | Upload, 1 MiB |
  | --- | --- | --- | --- | --- |
  | 50 ms | 41 MB/s | 9 MB/s | 40 MB/s | 15 MB/s |
  | 100 ms | 21 MB/s | 5 MB/s | 20 MB/s | 8 MB/s |

  On Kubernetes both settings belong to the `securityContext.sysctls` of the pod and count as safe from Kubernetes 1.32 with kernel 4.15 or newer; they do not work with host networking. The chart has no value for them.
- Budgets checked by the load test: gateway instance RSS ≤ 100 MB + 600 KB × active SSH sessions, at least 200 MB, and ≤ 200 MB + 256 KB × active sessions of other kinds (web terminals, databases, web applications); server replica RSS ≤ 300 MB + 64 KB × tunnel streams; PostgreSQL connections per replica ≤ `pool_max_conns` + 6.
- The two RSS terms above are not independent: a connection that runs a session is already counted in the term for active sessions (the session owns its connection), so do not add it again. A connection WITHOUT a session holds a small fixed amount of memory plus a wire term that grows with the bytes it has sent, up to a 256 KiB cap. These do not add an unbounded term: the gateway caps the unread SSH channel-window memory of all connections together at a quarter of `GOMEMLIMIT` (256 MiB when none is set) and, when that cap is reached, sheds down to an equal share for each person, and whoever holds less than that loses nothing. Every loss goes to the person who holds most at that moment: first the channels, the heaviest one first, then, when those were not enough, whole connections without a session. What is still being emptied when the gateway starts counts for its owner; what it takes now is subtracted at once. The share is met to within one channel. A channel that would give back next to nothing, such as a terminal or an idle stream, stays: at most 64 KiB, and all of them together an eighth of the cap. While people hold more than a quarter of the cap, only they lose something, so they can end below the others. Only when everybody with more has nothing left to lose does the next one lose. Channels that nobody empties go before those that are being emptied, but only among the channels of one person: the largest share loses an upload that still moves before a smaller one loses an upload that stands still. While closed channels are being emptied, the memory can be over the cap by up to half: for some seconds, or up to 4 minutes when a client takes waiting output slowly. A connection that lost a channel closes when the channel is not empty after 4 minutes, and before that when its client takes less than 160 KiB of output in 10 seconds (about 130 kbit/s), or, over 1.25 times the cap, nothing for 5 seconds. Over 1.5 times the cap, where the input of all users waits, such connections close after one second even when their clients read, the one that holds most first and no more than are needed. Beside idle sessions, an upload without a pause adds padding and control messages to the charge of its connection, until all channels of the connection are empty at the same moment: about 0.4 MiB for each GiB with OpenSSH, up to 1.3 MiB with other clients (measured). With 10 idle sessions and a cap of 192 MiB that is enough after about 480 GiB or 150 GiB (calculated); then channels of it are closed, and the connection stays open. So the budget is bounded by the active-session count plus that one window cap, never by a free-growing connection count. The cap bounds the LIVE (reachable) window memory; the process RSS can sit above it by the garbage the Go runtime keeps under `GOMEMLIMIT` until the next GC, so size `GOMEMLIMIT` to the container, not to the cap. The gauge is `werbot_gateway_ssh_window_bytes`; `werbot_gateway_ssh_window_refused_total` counts the evictions.
- Per-connection limits apply before a session exists: channel-open or global-request data over 4 KiB, a forwarded host name over 253 bytes, more than 512 concurrent channels (connections to remote forwards, `ssh -R`, take at most 448 of them together, so 64 stay for the channels the client opens itself), and a session environment over 64 KiB or 128 variables; other channel requests are capped at 4 KiB each.
- A channel whose session has ended counts until its client has confirmed the end: its unread input in the window limit, the channel itself among the 512 of its connection, also a connection to a remote forward. When the window limit is reached, its input is discarded, but not the output that is on its way to a reader in a pager. Besides its input it counts with 96 KiB in the window limit, for its output buffers, so with 48 MiB for the 512 of a connection. At most 64 of them may wait longer than 30 s, 6 MiB; the gateway closes a connection with more. When the window limit is reached and such channels hold more than a quarter of it, the gateway closes connections, also those with a running session: first those of the person with the most of these channels. Known limit: a restart of a target behind `ssh -D` or `-L` with hundreds of open streams ends them all at once, and until the client has answered, a round trip later, that person may be the one with the most. The same happens when the gateway itself closes hundreds of streams of a person because the window limit is reached. The calls that wait for a client add at most 0.7 MiB for a connection and 2.5 MiB for a person. The window limit applies to all connections together and takes first from whoever holds more than a quarter of it, the largest share first. The limit of channels applies to a connection, also when it comes through the [relay](gateway.md#relay), where every client has a connection of its own.
- Without `GOMEMLIMIT` set, the Go runtime targets roughly twice the live heap, so RSS can sit well above the window limit; `GOMEMLIMIT` bounds it, without the socket buffers. The window limit (a quarter of `GOMEMLIMIT`) then scales with the container.
- Size the container memory and `WERBOT_GATEWAY_MAX_SESSIONS` by memory, two regimes:

  | Sessions | Normal operation | Overload headroom |
  | --- | --- | --- |
  | 200 | ~220 MB, calculated | 310 MiB |
  | 500 | 367 MB measured, ~400 MB with reserve | 550 MiB |
  | 600 | ~460 MB, calculated | 630 MiB |
  | 1 000 | ~700 MB, calculated | 950 MiB |
  | 10 000 | ~6.1 GB, calculated | ~8 GiB |

  Normal operation is `RSS ≈ 100 MB + 600 KB × sessions` for SSH sessions. Plan at least 200 MB: a gateway with few sessions still holds memory of those that ended. A session through the [relay](gateway.md#relay) holds about a sixth more memory than a direct one; the formula covers both. Only 500 sessions are measured: relayed, a word and its answer every 5 seconds for 5 minutes, without `GOMEMLIMIT`, RSS of the process without the socket buffers of the kernel. The other rows are calculated with the formula. Sessions with much traffic or unread output need more. Under memory pressure size the container against the overload column, about `150 MiB + 0.8 MiB × sessions` (an upper bound with headroom; the 10 000 figure is extrapolated). Set `WERBOT_GATEWAY_MAX_SESSIONS` to about `(container_MiB − 150) / 0.8`: that gives about 5 000 for a 4 GiB container. Both columns are memory of the process, without the socket buffers of the kernel: with many waiting connections 1 GiB was not enough in the load test. The window cap bounds the per-session window memory, but the per-session connection and kernel cost is bounded only by `WERBOT_GATEWAY_MAX_SESSIONS`, so size that to the container, not just `GOMEMLIMIT`.
- Known limit: the exec decision of a command (classifier, path rules, policy) costs time in proportion to the bindings. The p99 stays under 5 ms at 1 000 bindings (tested on every run of the gateway tests). At 10 000 bindings and 200 command rules it measures 8–11 ms p99 and 3–4 ms p50 (person and agent, development machine). Splitting the policies per resource is planned for phase 3; until then keep an organization under about 1 000 bindings if every command must decide in 5 ms.
- The stand, method and results are in [test/load/README.md](../test/load/README.md) (Linux only, manual).
- Disabling a person through SCIM waits while another change of the same organization holds that person. Several such requests at once wait for each other, so closing the access can take some seconds, about 5 in the measurement. A request that does not get through is answered 503 with `Retry-After`; the same request sent again closes the access. While a transaction keeps holding that person's rows, every request gets this 503, after up to about 8 seconds, and the access stays open. Removing the person in the web UI needs the same rows and is refused as well. Find the transaction that holds them (`pg_stat_activity`, `pg_blocking_pids()` of a waiting connection), for example one opened by hand, and end it. Then the directory sends the request again, or an administrator removes the person in the web UI. `idle_in_transaction_session_timeout` ends a forgotten transaction by itself; for its value see [Audit export](audit-export.md#delivery-guarantees).

## Metrics

Prometheus text format. The listeners are not published outside:

- server: `WERBOT_METRICS_ADDR` serves `/metrics` (empty: disabled);
- gateway: `WERBOT_GATEWAY_HTTP_ADDR` serves `/readyz` and `/metrics`; the embedded gateway (`--with-gateway`) writes into the server registry;
- web: its own `WERBOT_METRICS_ADDR`.

| Metric | Process | Meaning |
| --- | --- | --- |
| `werbot_tunnel_streams` | server | Open gateway tunnel streams on this replica (gauge). |
| `werbot_relay_streams{kind}` | server | Streams and bridges for other replicas held by this replica (gauge; both kinds together at most 1000); `kind` is `web` for browser and agent streams, `ssh` for relayed SSH connections. |
| `werbot_relay_rejected_total{reason}` | server | Streams refused by this replica; `reason` is `origin`, `limit` (the replica is full), `user_limit` (one person holds 250), `timeout`, `ticket`, `unavailable` or `held` (the installation waits for its confirmation), for an SSH relay also `rate`, `auth`, `not_found` or `plan_limit`. |
| `werbot_snapshot_pushes_total` | server | Policy snapshots sent to gateways. |
| `werbot_snapshot_builds_cut_total` | server | Policy snapshot builds of this replica that were cut at their limit of 10 seconds, for all organizations together; the log line `tunnel: build snapshot, cut at the time limit` names the organization ([PostgreSQL](#postgresql)). |
| `werbot_outbound_stopped` | server | 1 while this replica waits for the confirmation of the installation or runs with `WERBOT_OUTBOUND=off`: no sessions, mail, background jobs or deletions. 0 is normal (gauge). `/readyz` stays 200, so alert on this metric. The log says why, at the start and once an hour ([what to do](failure-modes.md#a-restored-backup-and-a-copy-of-the-database)). |
| `werbot_outbound_stopped_seconds` | server | Seconds since the installation was stopped, restarts included; 0 on a replica that works (gauge). |
| `werbot_ratelimit_rejected_total{kind}` | server | API requests this replica refused with `429`; `kind` is `org` (`api_rate` of a plan) or `ip` (requests without a session) ([API requests](#api-requests)). |
| `werbot_org_top_requests{org_id}` | server | API requests of the 10 organizations with the most, in the last full 5 minutes on this replica, refused ones included (gauge). It is the only metric that names organizations. |
| `werbot_db_pool_acquired_conns` | server | Database pool connections in use (gauge). |
| `werbot_db_pool_total_conns` | server | Database pool connections open (gauge). |
| `werbot_db_system_tx_total{reason}` | server | Database transactions run as `werbot_system`, outside one organization ([database-roles.md](database-roles.md#organization-context)); `reason` is the reason the code gives, for example `login`, `maintenance` or `module` (every `Host.System` of a module). |
| `werbot_user_certs_issued_total` | server | SSH user certificates issued to `werbot` CLI sessions. |
| `werbot_key_store_sign_seconds{kind}` | server | Time of a signature with a CA or OAuth key in a key store, the store call included (histogram; `kind` is the store kind, [ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store)). |
| `werbot_key_store_sign_errors_total{kind}` | server | Signatures with a key store key that failed: store error, timeout, kind not registered or not licensed. |
| `werbot_recording_retention_skipped_total{reason}` | server | Recordings `recording.retention` kept although due; `reason` is `held` (a legal hold), `failed` (the hold check or the store failed, or a legal hold was being changed; retried next run) or `left_out` (the rest of the due recordings whose own bucket or data key cannot be used, not tried in this run; the log warning `recording retention: recordings that are due stay` names the organization). Recordings that wait for their `recording.lock` job are not counted. Recordings that only a plan's retention makes due are not counted while the plan cannot be confirmed: the job fails instead. |
| `werbot_audit_retention_kept_total{reason}` | server | Months of audit or query events that `audit.retention` kept although they are older than `WERBOT_AUDIT_RETENTION`, counted again in each daily run; `reason` is `held` (a legal hold, normal), `timeout` (the search for held events took more than 30 seconds) or `busy` (holds were being set, or a lock was not free). `timeout` and `busy` are tried again in the next run; when they grow every day, events stay longer than they should ([audit-export.md](audit-export.md#retention)). |
| `werbot_recording_store_unusual_answers_total{operation}` | server | Successful answers of the recordings bucket of the installation without an `ETag` header, which S3 sends with each; `operation` is `PutObject`, `UploadPart` or `GetObject`. 0 is normal ([failure-modes.md](failure-modes.md#a-recordings-bucket-that-does-not-answer-like-s3)). Own buckets of organizations are not counted: there such an answer is a failed request. |
| `werbot_recording_store_failures_total{operation}` | server | Requests to the recordings bucket of the installation that got no answer or a status of 500 or more; `operation` is `PutObject`, `GetObject`, or `CreateMultipartUpload`, `UploadPart` or `CompleteMultipartUpload` for an object of 32 MiB or more, such as the export of an organization. Each attempt counts, also when the next one succeeds, so single failures lose nothing: watch for a counter that keeps growing. A request that is given up counts when it has waited 5 seconds or longer. A refusal such as 403 or 404 is not counted, and neither is an error that S3 sends inside a 200 answer to `CompleteMultipartUpload`. The log warning `recordings bucket request failed` tells of each request that failed after its last attempt. Own buckets of organizations are not counted. |
| `werbot_audit_sink_lag_seconds{sink}` | server | Seconds the audit export sink is behind: since its last run without an error, or the age of the first event that waits, if that is more ([audit-export.md](audit-export.md#failing-sinks)) (gauge; every replica reads it from the database at each scrape, enabled sinks only). |
| `werbot_audit_sink_late_total{sink}` | server | Events a sink kind received with the delivery time because they were older than the kind's time window ([audit-export.md](audit-export.md#sink-kinds)). A counter per replica: the replica that delivered counts, so use `sum by (sink)`. |
| `werbot_mcp_tool_overhead_seconds` | server | Time of a remote MCP tool call outside the tool itself (histogram). |
| `werbot_gateway_query_overhead_seconds{type}` | gateway | Time the gateway adds to one checked operation: a database query, an `mcp` tool call, an SFTP operation (histogram; `type` is the resource type). |
| `werbot_gateway_sessions_active` | gateway | Sessions holding a `WERBOT_GATEWAY_MAX_SESSIONS` slot (gauge). |
| `werbot_gateway_sessions_rejected_total{reason}` | gateway | Refused new sessions; `reason` is `busy`, `user_limit`, `spool_full` or `not_ready`. |
| `werbot_gateway_module_updates_stuck` | gateway | 1 while an Enterprise module has not finished its work on the last policy snapshot after 6 seconds, else 0 (gauge). New sessions are refused, and running ones stay open on this gateway when their access is revoked or somebody ends them by hand, until the module finishes or the gateway is restarted. Restart it at once. `/readyz` stays 200, so alert on this metric ([gateway.md](gateway.md#enterprise-modules)). |
| `werbot_gateway_ssh_window_bytes` | gateway | Estimated unread SSH channel-window memory charged across all connections (gauge). |
| `werbot_gateway_ssh_window_refused_total` | gateway | SSH holders evicted because the window budget was full. |
| `werbot_gateway_ssh_logins_refused_total` | gateway | SSH connections refused because too many sign-ins were not finished ([gateway.md](gateway.md#readiness-shutdown-and-limits)). |
| `werbot_gateway_observer_drops_total` | gateway | Live view events an observer lost because it fell behind. |
| `werbot_gateway_panics_total` | gateway | Panics recovered by the gateway. |
| `werbot_gateway_spool_bytes` | gateway | Unsent recording bytes in the spool (gauge). |
| `werbot_gateway_tunnel_connected` | gateway | 1 while the tunnel stream is open and its latest snapshot compiled, else 0. |
| `werbot_gateway_session_bytes_total{direction}` | gateway | Session payload bytes; `direction` is `up` (client to target) or `down`. |
| `werbot_gateway_datagrams_total{direction}` | gateway | Session datagrams; `direction` is `up` or `down`. |
| `werbot_gateway_datagrams_dropped_total{reason}` | gateway | Datagrams dropped by the `udp` connector; `reason` is `flows` (more than 32 flows) or `size` (over 8192 bytes). |
| `werbot_gateway_kubernetes_command_bytes` | gateway | Memory the running `exec` and `attach` commands are counted with (gauge). |
| `werbot_gateway_kubernetes_commands_refused_total` | gateway | Commands refused because that memory was used up. `kubectl` tries SPDY after a refused WebSocket, so one refused `exec` can count twice. |
| `werbot_gateway_kubernetes_held_bytes` | gateway | Unread data of `exec` and `attach` in the memory all commands share (gauge). |
| `werbot_gateway_kubernetes_held_waits_total` | gateway | Times a frame of `exec` or `attach` waited because that memory was used up. |
| `werbot_gateway_health_checks_total{result}` | gateway | Resource health checks; `result` is `ok` or `fail`. |
| `werbot_gateway_denials_dropped_total` | gateway | Refused connections not reported: more than 100 per heartbeat. |
| `werbot_web_upstream_errors_total` | web | Proxied requests that failed to reach the API server (answered `503`). |

### Logs of one organization

A line that the server logs for a request of somebody signed in, or for a job of an organization, has the attribute `werbot.org_id`. Many lines name the organization in `org_id` instead or as well, so ask for both:

```sh
docker compose logs --no-log-prefix werbot | jq -c --arg org "<organization id>" 'select(."werbot.org_id" == $org or .org_id == $org)'
```

A line about a request without a session has neither.

## Upgrades

Server replicas run the same version N: stop every replica, then start the new version. A gateway runs N, N-1 or N-2 ([Version skew](api-stability.md#version-skew)), so upgrade the servers first, then the gateways one instance at a time, each to the version of the servers (a gateway older than N-2 goes first, to the version the servers run now). Order: [upgrading.md](upgrading.md#upgrade-a-cluster).

## Cluster example

`deploy/docker-compose.cluster.yaml` with `deploy/nginx.cluster.conf` (project `werbot-cluster`) starts:

- 2 `server` replicas without a published HTTP port;
- 2 `web` replicas;
- `lb` (nginx) with ports 8080 (to `web`), 8443 (tunnel) and 2222 (SSH) following [Load balancing](#load-balancing);
- `gateway-1` and `gateway-2` in the profile `gateways`;
- PostgreSQL and SeaweedFS with the bucket `werbot-recordings`.

It needs Docker Compose 2.23.1 or newer. The example and the `test/cluster` test stand share the project name and host ports: run one at a time.

1. Download `docker-compose.cluster.yaml`, `nginx.cluster.conf` and `.env.example` of your tag from `https://raw.githubusercontent.com/werbot/werbot/<tag>/deploy/` into one directory; copy `.env.example` to `.env`.
2. Fill `WERBOT_VERSION` (your tag), `WERBOT_SECRET_KEY` and `POSTGRES_PASSWORD` in `.env` as in [install.md](install.md#docker-compose).
3. Set `WERBOT_PUBLIC_URL` in `.env` to a DNS name or IP of this host that containers can reach, for example `http://<host-ip>:8080`. `localhost` does not work: gateways dial the tunnel at that host on port 8443. Find the IP with `hostname -I` (Linux) or `ipconfig getifaddr en0 || ipconfig getifaddr en1` (macOS). A change after the setup needs a [confirmation](failure-modes.md#confirm-the-installation).
4. Append the S3 keys: `echo "WERBOT_RECORDINGS_S3_ACCESS_KEY=$(openssl rand -hex 12)" >> .env` and `echo "WERBOT_RECORDINGS_S3_SECRET_KEY=$(openssl rand -hex 24)" >> .env`.
5. Start: `docker compose -f docker-compose.cluster.yaml up -d --wait`.
6. Open the UI (on this host `http://localhost:8080`; from another machine see [install.md](install.md#remote-access)) and complete Setup.
7. Gateways, Add gateway: name the pool and ignore the printed commands. Open the pool and Create join token with `max uses` of 2 or more. Append `WERBOT_GATEWAY_JOIN_TOKEN=<token>` to `.env`.
8. Start the gateways: `docker compose -f docker-compose.cluster.yaml --profile gateways up -d --wait`. Both instances show online.
9. Connect: `ssh -p 2222 <login>@<host>`.

Limits of the example:

- One host shows the topology but gives no high availability.
- SeaweedFS on one disk is not for production.
- The default network uses `172.28.0.0/24`; change it in the file if it is taken. Dynamic container addresses come from `172.28.0.128/25`. The server trusts `X-Forwarded-For` only from that range (the `web` replicas); `web` trusts only `lb` (`172.28.0.10`). Gateways sit in the separate `edge` network and reach only `lb`, so they cannot spoof client IPs to the server and never see `WERBOT_SECRET_KEY`, the database password or the S3 keys. In production keep only `lb` and the `web` replicas in the server network.
- Enrollment uses `--insecure-enroll` on the private `edge` network of one host; across hosts use an `https://` server URL.
- Scale with `docker compose -f docker-compose.cluster.yaml up -d --scale server=3` after checking the formula in [PostgreSQL](#postgresql), or `--scale web=3`.
