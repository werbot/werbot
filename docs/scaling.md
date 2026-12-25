# Scaling and high availability

Werbot scales horizontally and runs highly available in the Community edition. This guide covers topology, load balancing, PostgreSQL, recordings, gateway pools, Kubernetes, resources, metrics and a runnable cluster example.

## Topology

- N replicas of `werbot-server server` behind a load balancer.
- One PostgreSQL primary.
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
- keep an idle connection at least 60 seconds: the server pings every browser connection every 30 seconds (nginx: `proxy_read_timeout 1h;`, as in the example `nginx.cluster.conf`);
- pass `Origin` and the session cookie unchanged. `Origin` must equal the origin of `WERBOT_WEB_URL` (the relay takes a Bearer token and ignores both).

Any replica may take the WebSocket; no sticky sessions are needed.

### Internal listener

When a browser or a relayed SSH client lands on replica A and the gateway holds its tunnel on replica C, A bridges the stream to C over the internal listener.

- `WERBOT_INTERNAL_ADDR` (default `:8444`) is an mTLS-only listener (TLS 1.3, HTTP/2). It accepts only client certificates that the internal CA issued to a registered replica. Keep it on the private network; it needs no balancer.
- `WERBOT_INTERNAL_URL` is the address the other replicas dial. Its host is in the certificate of the listener, and it must resolve and be reachable from every replica. The default is `https://<os hostname>:<port>`. Replicas started by compose `deploy.replicas` report the container id as hostname; it resolves on a user-defined network, so the example works as is. Set the variable explicitly when the hostname does not resolve from the other replicas, and always on Kubernetes: use the pod IP, for example `https://$(POD_IP):8444`.
- With one replica nothing crosses the network, and no replica-to-replica connectivity is needed.
- Each replica holds at most 1000 streams (browser WebSockets, relayed SSH connections and bridges for other replicas). A browser whose own replica is full gets close code `4008`; when only the replica bridging the stream is full, the browser waits and gets `1011` (`error`) after 10 s.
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

- Roles and row-level security: [database-roles.md](database-roles.md). A transaction switches its role and sets its organization in the round trip of its `BEGIN`, so row-level security adds no round trip and no connection. The overhead budget is 50 µs at p99 over a plain `BEGIN` (`TestHotPathInOrg`, 5000 pairs, best of 3); `make bench-hot` checks it.
- Pool size per replica: `pool_max_conns` in `WERBOT_DATABASE_URL`.
- Connection budget: `replicas × (pool_max_conns + 4) ≤ max_connections` (the 4 are the `LISTEN` connection, the start-up work and up to 2 connections that read [organization keys](organization-data.md#keys)). Example: 3 × (20 + 4) = 72 ≤ 100.
- Audit export: the `export` queue runs 4 workers per replica (shared by the export of sinks and the query log ingest of recordings in the storage of the installation), and an export job holds one pool connection while it delivers (up to 15 s per batch for the core kinds, up to the kind's timeout for a module kind). A module kind that waits for the SIEM's acknowledgement (Splunk HEC with indexer acknowledgement) holds its worker and connection for that wait, up to 5 minutes 30 seconds, so a few slow SIEM sinks can fill the queue of a replica. Count these 4 connections in `pool_max_conns` and set it to at least 10 per replica. Each sink has one executor across all replicas ([audit-export.md](audit-export.md#delivery-guarantees)).
- Recordings: the `recordings` queue runs 2 workers per replica for `recording.lock` and `recording.retention`, up to 9 minutes for each job when buckets are slow. Two slow lock jobs can delay the daily retention, and the retention can delay a lock.
- Query logs in own buckets: the `querylog_own` queue runs 2 workers per replica for `querylog.ingest` of recordings in the [own bucket](organization-data.md#own-recording-bucket) of an organization. A bucket that does not answer holds a worker for 5 s per request, so query logs of other organizations with an own bucket can come later. Those of recordings in the storage of the installation and the audit export do not wait for it.
- Exports of organizations: the job `orglife.export` runs in the `org_export` queue with 1 worker per replica and, when the organization has an [own bucket](organization-data.md#own-recording-bucket), in `org_export_own` with 2. An attempt may take up to 6 hours, then the export fails. A failed attempt is made again after 1 minute, 10 minutes, 1 hour and 3 hours, always from the beginning. An export that ready ones refuse because their data key is lost is not tried again. A replica that stops gives its exports back, and another one starts them again. After a crash an export starts again 6 hours and 10 minutes after the attempt began, plus the pause that follows this attempt (1 minute to 3 hours). After a crash in the last attempt it does not start again, and the export ends as failed. The hourly job `orglife.purge` in the `maintenance` queue deletes old exports; for those in an own bucket it queues `orglife.purge_own` in `org_export_own`, which can hold one of the two workers for up to 9 minutes an hour for each organization while its bucket is slow. An export holds one pool connection while it reads a table, a day of events or the data about a recording, and none while it moves chunks. It uses up to 32 MiB of memory for the upload and up to 4 MiB for the recording it reads, 8 chunks at once over 8 connections to the storage. It also needs disk space, and without a bucket for recordings a lot of it: [Disk space for exports](#disk-space-for-exports).
- Long write transactions anywhere on the PostgreSQL cluster delay audit export; set `idle_in_transaction_session_timeout` above the longest sink delivery (5 minutes 30 seconds for Splunk HEC with acknowledgement; for example `10min`) ([audit-export.md](audit-export.md#delivery-guarantees)).
- Retention by plan ([usage.md](usage.md#retention-by-plan)) deletes one UTC day of one organization in a transaction. A day that needs more than `statement_timeout`, about 7 million query events of one organization on our test machine with 30 s, is rolled back in every run and stays; the server logs `audit retention: organization skipped`. The run stops there for the organization, so that day and the later ones stay; only when it is a day of query events do audit events still go, one day a run. `statement_timeout` above 1 minute does not help: one turn of the job for an organization ends after 1 minute.
- `statement_timeout` defaults to `30s`; override it in the URL. An exhausted pool answers `Unavailable` instead of hanging. `jit` defaults to `off`.
- High availability is the operator's job (Patroni, CloudNativePG). A failover needs no Werbot restart.
- Read replicas are not used.

## Database connections

The `postgres` connector opens one database connection per session and keeps no pool between sessions. The proxy parses message headers only and copies `DataRow` and `CopyData` through. Budgets for a simple or prepared query added by the gateway (best of 3 runs, 5000 measured operations after 200 warm-up): p50 at most 100 µs, p99 at most 500 µs. A streamed result keeps at least 0.9 of the direct throughput. Connect adds at most 30 ms at p99. Check them on a database next to the gateway with `make bench-hot`. The metrics are in [databases.md](databases.md#metrics).

Query checks ([databases.md](databases.md#query-checks)) keep the same budgets for a repeated text or a prepared execute; a new text adds at most 2 ms at p99. The SQL parser is libpg_query compiled to WebAssembly and costs memory: about 290 MiB of RSS once warmed up, and up to about 700 MiB after large queries (WebAssembly memory is never given back). It warms up lazily, in the background, when the policy snapshot first holds a resource of a type with queries; until it is ready every query is `opaque` (agents are refused, people with query rules get `opaque`). A gateway without database resources never loads it, and neither does a server until a `TestCommand` with SQL. Size the memory limit of database gateways for it, and set `GOMEMLIMIT` from that limit.

The `redis`, `mongodb` and `elasticsearch` connectors keep the same budgets (a Redis pipeline adds at most 0.5 ms at p99 per command). Their streamed reply is measured against a real database, the stand of `make e2e-databases`. For `redis` and `mongodb` the streamed reply keeps at least 0.9 of the throughput of a minimal relay in the same run (a test-only relay that shares no gateway code: one plain copy per direction, no splice), not of the direct throughput: on a host whose CPU bounds the direct read, no relay hop that copies the reply reaches 0.9 of direct. The test logs direct, relay and gateway throughput. A `redis` or `mongodb` session reads its database replies ahead on a goroutine of its own into at most 4 buffers of 64 KiB (256 KiB per session), so a database read overlaps the write of the reply to the client. Their gateway memory per session is bounded by the largest request they buffer: a Redis command is at most 48 MiB (up to about 2 to 4 times that while it is read and copied), a MongoDB message at most 48 MiB (about twice that while a compressed one is inflated) and an Elasticsearch request body at most 48 MiB. A masked reply of a person is buffered too: a Redis value or an Elasticsearch reply up to 48 MiB. Size the memory limit of database gateways for several such sessions at once, see [redis.md](redis.md#limits), [mongodb.md](mongodb.md#frames-and-limits) and [elasticsearch.md](elasticsearch.md#limits).

The `mysql` connector also opens one database connection per session and relays reply packets without assembling them. It keeps the same budgets for a person with query rules, an agent session and a prepared execute: p50 at most 100 µs and p99 at most 500 µs added; a new text adds at most 2 ms at p99; a streamed result keeps at least 0.9 of the throughput of a minimal relay to the same server in the same run (Linux only); connect adds at most 30 ms at p99. On a development machine with the in-process test server the measured additions are about 50 to 70 µs at p50, 60 to 110 µs at p99 for a new text, and 0.4 to 0.8 ms at p99 for connect. The classifier adds p99 of about 90 µs for a corpus text. `make bench-hot` runs these checks too ([databases.md](databases.md#mysql-query-checks)).

## Session recordings

The file system (`WERBOT_DATA_DIR/recordings`, used while `WERBOT_RECORDINGS_S3_BUCKET` is empty) is for one server replica or a ReadWriteMany volume. With more than one replica use S3-compatible storage (AWS S3, R2, SeaweedFS) through `WERBOT_RECORDINGS_S3_*`. Otherwise chunks of one session land on different nodes and `Verify` reports `chunk_missing`. Before you change from one bucket or directory to another, copy the objects there and read [configuration.md](configuration.md#session-recordings).

An unreachable S3 does not drop sessions: chunks wait in the gateway spool and upload later.

The access key of the bucket needs `s3:PutObject`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:DeleteObject`, `s3:DeleteObjectVersion`, `s3:ListBucket`, `s3:ListBucketVersions`, `s3:GetBucketVersioning`, `s3:GetBucketObjectLockConfiguration`, `s3:GetObjectRetention`, `s3:GetObjectLegalHold` and `s3:AbortMultipartUpload`. Without the lock configuration no organization can be deleted, and without the listings no [purge](organization-data.md#delete-the-organization) begins. WORM rules of Werbot Enterprise need [more](https://docs.werbot.com/enterprise/worm/). Name the storage the same way on every server: same endpoint and bucket, or the same directory.

Every object is written with `Content-MD5` (`internal/session/recstore/s3.go:91`). Finishing a recording writes its signed manifest as the object `manifest.json` beside its chunks (`internal/session/recording.go:20`, [object keys](organization-data.md#session-recordings)) and keeps the version id S3 returns for every chunk and the manifest; replay, `Verify` and query logs read exactly those versions, so a newer object under the same key is never read.

On a versioned bucket (S3 Object Lock needs one; [Werbot Enterprise](enterprise.md) WORM recordings lock the objects) storage grows with versions. Retention deletes the exact versions of a recording. A chunk that a gateway re-sent after a rollback, and recordings written before this release, are deleted by key: that adds a delete marker and leaves the old version noncurrent. Add a lifecycle rule that expires noncurrent versions; Object Lock still keeps a locked version until its retention date. Add another one that aborts incomplete multipart uploads after 7 days (`AbortIncompleteMultipartUpload`), to every bucket, with or without versions: an export of an organization is uploaded in parts, and a server that is killed leaves the parts of an unfinished upload in the bucket, where they are not listed as objects but cost storage. Keep the organization's recording retention at or above the bucket's default retention: a recording whose versions are only partly unlocked loses its unlocked chunks and keeps its row, and replays fail until the rest can be deleted too.

### Disk space for exports

An [export of an organization](organization-data.md#export) is one archive with its tables, its events and all its recordings, about as large as the recordings themselves. Owners start exports themselves, one in 24 hours for each organization.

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
- Remove a retired instance with Delete instance (its tunnel closes). Instances whose certificate expired more than 24 h ago and tokens that expired more than 7 days ago are deleted automatically.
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

- `GOMEMLIMIT` = 90% of the container memory limit (a 1 GiB limit gives `GOMEMLIMIT=920MiB`).
- Open files: `ulimit -n` at least 4 × `WERBOT_GATEWAY_MAX_SESSIONS` (default 10000, so 40000) plus 32 × the expected UDP sessions (up to 32 sockets per UDP session). Go raises the soft limit to the hard limit, so the hard limit matters: compose `ulimits: { nofile: 65536 }`, systemd `LimitNOFILE=65536`.
- Cluster commands (`exec`, `attach`, and `cp`, which is an `exec`): a gateway process gives them together half of `GOMEMLIMIT`, or 768 MiB when it is not set. A quarter of that, at most 128 MiB, is for data that waits unread. The rest is for the commands, each counted with 3.4 MiB (SPDY client) or 2 MiB (WebSocket client, the default of `kubectl`), and with 2.75 MiB more when it comes over [`werbot connect`](kubernetes.md#werbot-connect), for the window of its SSH channel. The limit counts the usual use of that channel and is not an exact bound for a client that means harm. A command over the limit is refused with `werbot: too many commands run on this gateway, try again later`; other sessions and API requests go on. A command that waits for an approval counts too. `port-forward` does not count. It takes less than 0.4 MiB while its data flows. It can hold about 2.6 MiB more over `werbot connect` when the pod takes nothing.

  | `GOMEMLIMIT` | SPDY | WebSocket | SPDY, `werbot connect` | WebSocket, `werbot connect` |
  | --- | --- | --- | --- | --- |
  | not set | 186 | 315 | 103 | 133 |
  | `700MiB` (server with 1 GiB) | 76 | 129 | 42 | 54 |
  | `920MiB` (container with 1 GiB) | 100 | 169 | 55 | 72 |
  | `1600MiB` (server with 2 GiB) | 195 | 330 | 108 | 140 |
  | `1843MiB` (container with 2 GiB) | 230 | 390 | 128 | 165 |

  The table gives how many commands of one kind alone fit.

  These numbers, and the machine sizes below, are calculated from the measured cost of one command; no machine was filled to the limit. There is no quota for a person: one user can take the whole limit, also with commands that wait for an approval. The log line of a refusal names the user with most commands.

- Without `GOMEMLIMIT` a gateway that serves clusters needs a machine with 2 GiB of memory. On a server that runs only the gateway set `GOMEMLIMIT=700MiB` with 1 GiB of memory and `GOMEMLIMIT=1600MiB` with 2 GiB; in a systemd unit that is `Environment=GOMEMLIMIT=700MiB`. Keep it at 450 MiB or more. A gateway that also checks database queries needs the memory of the SQL parser on top ([Database connections](#database-connections)).
- Data of a command that the other side does not read waits in the gateway: at most 1 MiB for a command (512 KiB with a WebSocket client) and 32 MiB for a session. Each SPDY side has 160 KiB of its own; beyond that all commands share the part above. A side without room waits and loses nothing: it goes on when its data is read, and ends with the idle timeout. A session with neither an idle timeout nor a maximum duration keeps such a command.
- Budgets checked by the load test: gateway instance RSS ≤ 200 MB + 256 KB × active sessions; server replica RSS ≤ 300 MB + 64 KB × tunnel streams; PostgreSQL connections per replica ≤ `pool_max_conns` + 4.
- The two RSS terms above are not independent: a connection that runs a session is already counted in `256 KB × active sessions` (the session owns its connection), so do not add it again. A connection WITHOUT a session holds a small fixed amount of memory plus a wire term that grows with the bytes it has sent, up to a 256 KiB cap. These do not add an unbounded term: the gateway caps the unread SSH channel-window memory of all connections together at a quarter of `GOMEMLIMIT` (192 MiB when none is set) and, when that cap is reached, sheds the busiest holders — a session's heaviest channel first, then whole sessionless connections. So the budget is bounded by the active-session count plus that one window cap, never by a free-growing connection count. The cap bounds the LIVE (reachable) window memory; the process RSS can sit above it by the garbage the Go runtime keeps under `GOMEMLIMIT` until the next GC, so size `GOMEMLIMIT` to the container, not to the cap. The gauge is `werbot_gateway_ssh_window_bytes`; `werbot_gateway_ssh_window_refused_total` counts the evictions.
- Per-connection limits refuse abuse before a session exists: channel-open or global-request data over 4 KiB, a forwarded host name over 253 bytes, more than 512 concurrent channels (connections to remote forwards, `ssh -R`, take at most 448 of them together, so 64 stay for the channels the client opens itself), and a session environment over 64 KiB or 128 variables; other channel requests are capped at 4 KiB each.
- A channel whose session has ended counts until its client has confirmed the end: its unread input in the window limit, the channel itself among the 512 of its connection, also a connection to a remote forward. When the window limit is reached, its input is discarded, but not the output that is on its way to a reader in a pager. For planning, count up to 96 KiB for such a channel besides its input, so 48 MiB for the 512 of a connection. The calls that wait for a client add at most 0.7 MiB for a connection and 2.5 MiB for a person. The window limit applies to all connections together and takes first from whoever holds more than a quarter of it. The limit of channels applies to a connection, also when it comes through the [relay](gateway.md#relay), where every client has a connection of its own.
- Without `GOMEMLIMIT` set, the Go runtime targets roughly twice the live heap, so RSS can sit well above the window limit; set `GOMEMLIMIT` to 90% of the container limit to bound it. The window limit (a quarter of `GOMEMLIMIT`) then scales with the container.
- Size the container memory and `WERBOT_GATEWAY_MAX_SESSIONS` by memory, two regimes:

  | Sessions | Normal operation | Overload headroom |
  | --- | --- | --- |
  | 200 | ~250 MB | 310 MiB |
  | 600 | ~350 MB | 630 MiB |
  | 1 000 | ~460 MB | 950 MiB |
  | 10 000 | ~2.7 GB | ~8 GiB |

  Normal operation is `RSS ≈ 200 MB + 256 KB × sessions`. Under memory pressure size the container against the overload column, about `150 MiB + 0.8 MiB × sessions` (an upper bound with headroom; the 10 000 figure is extrapolated). Set `WERBOT_GATEWAY_MAX_SESSIONS` to about `(container_MiB − 150) / 0.8`: a 1 GiB container holds about 1 100 sessions, a 4 GiB container about 5 000. The window cap bounds the per-session window memory, but the per-session connection and kernel cost is bounded only by `WERBOT_GATEWAY_MAX_SESSIONS`, so size that to the container, not just `GOMEMLIMIT`.
- Known limit: the exec decision of a command (classifier, path rules, policy) costs time in proportion to the bindings. The p99 stays under 5 ms at 1 000 bindings (tested on every run of the gateway tests). At 10 000 bindings and 200 command rules it measures 8–11 ms p99 and 3–4 ms p50 (person and agent, development machine). Splitting the policies per resource is planned for phase 3; until then keep an organization under about 1 000 bindings if every command must decide in 5 ms.
- The stand, method and results are in [test/load/README.md](../test/load/README.md) (Linux only, manual).

## Metrics

Prometheus text format. The listeners are not published outside:

- server: `WERBOT_METRICS_ADDR` serves `/metrics` (empty: disabled);
- gateway: `WERBOT_GATEWAY_HTTP_ADDR` serves `/readyz` and `/metrics`; the embedded gateway (`--with-gateway`) writes into the server registry;
- web: its own `WERBOT_METRICS_ADDR`.

| Metric | Process | Meaning |
| --- | --- | --- |
| `werbot_tunnel_streams` | server | Open gateway tunnel streams on this replica (gauge). |
| `werbot_relay_streams{kind}` | server | Streams and bridges for other replicas held by this replica (gauge; both kinds together at most 1000); `kind` is `web` for browser and agent streams, `ssh` for relayed SSH connections. |
| `werbot_relay_rejected_total{reason}` | server | Streams refused by this replica; `reason` is `origin`, `limit`, `timeout`, `ticket` or `unavailable`, for an SSH relay also `rate`, `auth`, `not_found` or `plan_limit`. |
| `werbot_snapshot_pushes_total` | server | Policy snapshots sent to gateways. |
| `werbot_db_pool_acquired_conns` | server | Database pool connections in use (gauge). |
| `werbot_db_pool_total_conns` | server | Database pool connections open (gauge). |
| `werbot_db_system_tx_total{reason}` | server | Database transactions run as `werbot_system`, outside one organization ([database-roles.md](database-roles.md#organization-context)); `reason` is the reason the code gives, for example `login`, `maintenance` or `module` (every `Host.System` of a module). |
| `werbot_user_certs_issued_total` | server | SSH user certificates issued to `werbot` CLI sessions. |
| `werbot_key_store_sign_seconds{kind}` | server | Time of a signature with a CA or OAuth key in a key store, the store call included (histogram; `kind` is the store kind, [ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store)). |
| `werbot_key_store_sign_errors_total{kind}` | server | Signatures with a key store key that failed: store error, timeout, kind not registered or not licensed. |
| `werbot_recording_retention_skipped_total{reason}` | server | Recordings `recording.retention` kept although due; `reason` is `held` (a legal hold), `failed` (the hold check or the store failed; retried next run) or `left_out` (the rest of the due recordings whose own bucket or data key cannot be used, not tried in this run; the log warning `recording retention: recordings that are due stay` names the organization). Recordings that wait for their `recording.lock` job are not counted. Recordings that only a plan's retention makes due are not counted while the plan cannot be confirmed: the job fails instead. |
| `werbot_audit_sink_lag_seconds{sink}` | server | Seconds since the audit export sink last delivered, else since it was created (gauge; every replica reads it from the database at each scrape, enabled sinks only). |
| `werbot_audit_sink_late_total{sink}` | server | Events a sink kind received with the delivery time because they were older than the kind's time window ([audit-export.md](audit-export.md#sink-kinds)). A counter per replica: the replica that delivered counts, so use `sum by (sink)`. |
| `werbot_mcp_tool_overhead_seconds` | server | Time of a remote MCP tool call outside the tool itself (histogram). |
| `werbot_gateway_query_overhead_seconds{type}` | gateway | Time the gateway adds to one checked operation: a database query, an `mcp` tool call, an SFTP operation (histogram; `type` is the resource type). |
| `werbot_gateway_sessions_active` | gateway | Sessions holding a `WERBOT_GATEWAY_MAX_SESSIONS` slot (gauge). |
| `werbot_gateway_sessions_rejected_total{reason}` | gateway | Refused new sessions; `reason` is `busy`, `spool_full` or `not_ready`. |
| `werbot_gateway_ssh_window_bytes` | gateway | Estimated unread SSH channel-window memory charged across all connections (gauge). |
| `werbot_gateway_ssh_window_refused_total` | gateway | SSH holders evicted because the window budget was full. |
| `werbot_gateway_observer_drops_total` | gateway | Live view events an observer lost because it fell behind. |
| `werbot_gateway_panics_total` | gateway | Connector panics recovered by the pipeline. |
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
3. Set `WERBOT_PUBLIC_URL` in `.env` to a DNS name or IP of this host that containers can reach, for example `http://<host-ip>:8080`. `localhost` does not work: gateways dial the tunnel at that host on port 8443. Find the IP with `hostname -I` (Linux) or `ipconfig getifaddr en0 || ipconfig getifaddr en1` (macOS).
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
