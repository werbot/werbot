# Load tests

Manual, not part of CI. Criteria: design doc 10 §8.3 (L1–L5) and §10.1 (budgets); L6: design doc 13 §14 and §4.1 (hot-path budgets).

## Run

Linux host, Docker with Compose v2, Go 1.27.4, `ulimit -n 65536`.
`make load` runs L1–L6, each on a fresh stand (`test/cluster/docker-compose.yaml`), removed after the test.
One test: `make load LOAD_TESTS=L2`. Smaller run: `LOAD_ARGS='-load.sessions=100 -load.duration=1m'`.
Flags (defaults are the design-doc profile): `-load.sessions=5000`, `-load.rate=100` (new SSH sessions per second), `-load.duration=10m` (L1/L3), `-load.idle=5m` (L4 hold), `-load.tcp=500`, `-load.udp=100` (L1 mix), `-load.instances=200`, `-load.resources=10000` (L2), `-load.agent-runs=20`, `-load.agent-rate=1000` (ssh_exec calls per minute in total), `-load.agent-duration=10m` (at most 1h), `-load.relays=500` (web terminals, then as many SSH clients), `-load.relay-hold=2m` (L5), `-load.l6-samples=5000`, `-load.l6-sessions=50`, `-load.l6-events=600000` (L6).
The SSH target and the echo targets run in the test process and listen on the Docker bridge address, so allow traffic from the Docker networks to the host. The harness dials nginx on its bridge IP (`10.231.0.10`), not the docker-proxy port.
Every criterion prints a `RESULT | <load> | <metric> | <criterion> | <result> | PASS/FAIL` line.

## How it is measured

- RSS: `VmRSS` from `/proc/<pid>/status`, pid from `docker inspect -f '{{.State.Pid}}'`, every 5 s.
  `docker stats` is not used: cgroup memory includes page cache (gateway spool files).
- Budgets use decimal units. Gateway with SSH sessions (L1, L3, L4, L5 `RelaysSSH`): 100 MB + 600 kB × active sessions, at least 200 MB. It comes from 500 relayed SSH sessions on one gateway, a word and its answer every 5 s, no `GOMEMLIMIT`: 367 MB after 5 minutes, flat from then on. The numbers for more sessions are calculated. The 200 MB are for a gateway with few sessions, which still holds memory of those that ended. Gateway in the other loads (web terminals, agent `ssh_exec`, databases, `Apps`): 200 MB + 256 kB × active sessions. Server: 300 MB + 64 kB × (tunnel streams + relay streams).
  Each sample uses the counters from the same moment (`werbot_gateway_sessions_active`, `werbot_tunnel_streams`, `werbot_relay_streams`).
  The result row shows the sample with the highest RSS and its budget; PASS needs no sample over its own budget.
- Connect latency: from the start of the TCP dial to the `ready` line printed by the target shell. SSH sessions only (the L1 mix is not counted). p99 is nearest-rank.
- L2 latency: from just before the binding change request to the first snapshot with a version other than the previous one on each instance. Every instance must receive it within 30 s.
- Postgres connections: `pg_stat_activity` grouped by replica address, ≤ `pool_max_conns` (20) + 6 = 26. Postgres runs with `log_min_duration_statement=250`; the "slow statements" rows are references.

## L5: agents and relays

`make load LOAD_TESTS=L5`. One stand, three subtests; one of them alone: `make load LOAD_TESTS=L5/RelaysSSH`.

- `AgentExec`: `-load.agent-runs` `werbot mcp` processes (agents `load-<i>`, limits `max_actions 1000`, `max_duration 1h`, `max_concurrent 32`) send `-load.agent-rate` `ssh_exec` calls (`echo load`, a read) a minute in total for `-load.agent-duration` through the pool front. One run takes at most 1 000 tool calls (`MaxToolCallsPerRun`, `list_resources` included): the test stops before the start when rate ÷ runs × minutes + 1 is over 1 000. Criteria: 0 failed calls, every call answered, one `session` row per call (`agent_run_id`), RSS of gateways and replicas within budget in every sample.
- `Relays`: `gw2` is stopped (the stand is restored after the test), `-load.relays` web terminals of server2 reach the host load target through gw1, so each is a browser stream on server2 and a bridge on server1; each writes one line every 5 s for `-load.relay-hold`. Criteria: `werbot_relay_streams` equals the terminal count on server2 and on server1, no terminal breaks, `werbot_relay_rejected_total{reason="limit"}` is 0, RSS within budget (tunnel + relay streams). `relay.MaxStreams` is 1 000 a replica, so 500 fit. One person holds at most 250 of them (`relay.MaxUserStreams`), so the test adds a member for each further 250.
- `RelaysSSH`: the topology of `Relays` for SSH clients, after a restart of the replicas and gateways: the memory of the web terminals goes back to the system only minutes after they left, so it would count for the first SSH clients. With `gw2` stopped, `-load.relays` clients log in with a CLI token through `/v1/ssh` of server2 and the bridge of server1, 250 for each person (`relay.MaxUserStreams`). Every person opens one client each 550 ms, below the 120 opens a minute of the relay (`relay.RelayUserOpenLimit`), so 500 clients of two people need about 2 minutes 20 s. Every client sends a word every 5 s and waits for the answer of the target, from its start to the end of `-load.relay-hold`, which begins when all are open. Criteria: no client breaks and no answer takes longer than 10 s, `werbot_relay_streams{kind="ssh"}` equals the client count on server2 and on server1 at the end of the hold and is 0 on both after the clients left, the relay refuses no open for any reason, RSS within budget.
- Smaller run: `LOAD_ARGS='-load.agent-rate=200 -load.agent-duration=1m -load.relays=50'`.

### L5 stand and results

Run of 2026-12-29, all three subtests, default profile (500 relayed terminals and 500 relayed SSH clients, each held 2 minutes). All rows PASS, exit code 0.

| Field | Value |
|---|---|
| Date | 2026-12-29 (1 075 s without the image build) |
| Werbot commit | d009029a with uncompressed frames between the replicas and the SSH budget |
| Host | 8 vCPU Intel Xeon Gold 6548N (KVM), 31 GiB RAM; nothing else runs on it |
| Kernel | 6.8.0-155-generic |
| Docker, Compose, Go | 29.1.3, 5.5.0, 1.27.5 |
| Command | `ulimit -n 65536; make load LOAD_TESTS=L5` |

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L5 | agent ssh_exec errors | 0 | 0 of 10000 | PASS |
| L5 | agent ssh_exec p99 | reference | 77ms | PASS |
| L5 | RSS gw1 / gw2 (AgentExec) | ≤ budget | max 89.6 / 88.7 MB, budget 200 MB; 0 of 120 samples over | PASS |
| L5 | RSS server1 / server2 (AgentExec) | ≤ budget | max 205.3 / 127.6 MB, budget 300.1 MB; 0 of 120 samples over | PASS |
| L5 | terminals broken during the hold | 0 | 0 | PASS |
| L5 | werbot_relay_streams server2 / server1 | 500 / 500 | 500 / 500 | PASS |
| L5 | RSS gw1 (Relays) | ≤ budget | max 241.4 MB, budget 328.0 MB at 500 active; 0 of 32 samples over | PASS |
| L5 | RSS server1 / server2 (Relays) | ≤ budget | max 258.5 / 243.1 MB, budget 332.1 / 332.0 MB; 0 of 32 samples over | PASS |
| L5 | SSH clients broken before the end of the hold | 0 | 0 | PASS |
| L5 | SSH echoes answered | ≥ 11500 | 19146 | PASS |
| L5 | SSH echo p50 / p99 | reference | 1ms / 11ms | PASS |
| L5 | werbot_relay_streams{kind="ssh"} server2 / server1, then after the clients left | 500 / 500, 0 / 0 | 500 / 500, 0 / 0 | PASS |
| L5 | werbot_relay_rejected_total (Relays, RelaysSSH) | 0 | 0, 0 | PASS |
| L5 | RSS gw1 (RelaysSSH) | ≤ budget | max 326.6 MB, budget 400.0 MB at 500 active; 0 of 59 samples over | PASS |
| L5 | RSS server1 / server2 (RelaysSSH) | ≤ budget | max 227.4 / 216.9 MB, budget 309.7 / 327.1 MB at 151 / 424 active; 0 of 59 samples over | PASS |

Release-gate run of 2026-12-02, one `make load` with L6 ([L6 stand and results](#l6-stand-and-results)): default profile (20 runs at 1 000 calls a minute for 10 minutes, 500 relayed terminals held 2 minutes). All rows PASS, exit code 0.

| Field | Value |
|---|---|
| Date | 2026-12-02 (run 22:34–22:52 UTC, L5 and L6) |
| Werbot commit | beb88fa2 |
| Host | 8 vCPU AMD EPYC-Milan (KVM, 4 cores × 2 threads), 30 GiB RAM, 225 GB disk; nothing else runs on it |
| OS, kernel | Ubuntu 26.04.1 LTS, 7.0.0-44-generic |
| Docker, Compose, Go | 29.10.1, 5.8.1, 1.27.4 |
| Command | `ulimit -n 65536; make load LOAD_TESTS='L5 L6'` |

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L5 | agent ssh_exec errors | 0 | 0 of 10000 | PASS |
| L5 | agent ssh_exec answered | 10000 | 10000 | PASS |
| L5 | agent sessions recorded | = calls | 10000 of 10000 | PASS |
| L5 | agent ssh_exec rate | reference | 1000/min over 20 runs | PASS |
| L5 | agent ssh_exec p99 | reference | 54ms | PASS |
| L5 | RSS gw1 / gw2 (AgentExec) | ≤ budget | max 81.2 / 80.7 MB, budget 200 MB; 0 of 120 samples over | PASS |
| L5 | RSS server1 / server2 (AgentExec) | ≤ budget | max 193.7 / 113.6 MB, budget 300.1 MB; 0 of 120 samples over | PASS |
| L5 | terminals broken during the hold | 0 | 0 | PASS |
| L5 | werbot_relay_streams server2 / server1 | 500 / 500 | 500 / 500 | PASS |
| L5 | werbot_relay_rejected_total{reason="limit"} | 0 | 0 | PASS |
| L5 | RSS gw1 (Relays) | ≤ budget | max 236.9 MB, budget 328.0 MB at 500 active; 0 of 32 samples over | PASS |
| L5 | RSS server1 (Relays) | ≤ budget | max 299.7 MB, budget 332.1 MB at 501 active; 0 of 32 samples over | PASS |
| L5 | RSS server2 (Relays) | ≤ budget | max 142.8 MB, budget 332.0 MB at 500 active; 0 of 32 samples over | PASS |

Run 11 of 2026-11-25 ([L5 run history](#l5-run-history)), default profile. All rows PASS, exit code 0.

| Field | Value |
|---|---|
| Date | 2026-11-25 (run 16:45–16:59 UTC) |
| Host | 8 vCPU AMD EPYC-Milan (KVM), 30 GiB RAM, 225 GB disk; nothing else runs on it |
| OS, kernel | Ubuntu 24.04.5 LTS, 6.8.0-151-generic |
| Docker, Compose, Go | 29.10.1, 5.8.0, 1.27.4 |
| Command | `make load LOAD_TESTS=L5` |

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L5 | agent ssh_exec errors | 0 | 0 of 10000 | PASS |
| L5 | agent ssh_exec answered | 10000 | 10000 | PASS |
| L5 | agent sessions recorded | = calls | 10000 of 10000 | PASS |
| L5 | agent ssh_exec rate | reference | 1000/min over 20 runs | PASS |
| L5 | agent ssh_exec p99 | reference | 58ms | PASS |
| L5 | RSS gw1 / gw2 (AgentExec) | ≤ budget | max 63.0 / 63.3 MB, budget 200 MB; 0 of 120 samples over | PASS |
| L5 | RSS server1 / server2 (AgentExec) | ≤ budget | max 172.7 / 96.9 MB, budget 300.1 MB; 0 of 120 samples over | PASS |
| L5 | terminals broken during the hold | 0 | 0 | PASS |
| L5 | werbot_relay_streams server2 / server1 | 500 / 500 | 500 / 500 | PASS |
| L5 | werbot_relay_rejected_total{reason="limit"} | 0 | 0 | PASS |
| L5 | RSS gw1 (Relays) | ≤ budget | max 207.5 MB, budget 328.0 MB at 500 active; 0 of 32 samples over | PASS |
| L5 | RSS server1 (Relays) | ≤ budget | max 259.5 MB, budget 332.1 MB at 501 active; 0 of 32 samples over | PASS |
| L5 | RSS server2 (Relays) | ≤ budget | max 122.7 MB, budget 332.0 MB at 500 active; 0 of 32 samples over | PASS |

Found by the first L5 runs and fixed before this one:

- `ssh_exec` reported `ok` with empty output when the gateway could not reach the resource; it now reports `error` with the gateway's text (`docs/agents.md`). On a 2 vCPU host the stand's target dropped 14–30 of 10 000 handshakes under this rate; on this host none.
- server1 held 406–415 MB with 500 bridges (budget 332 MB): the Go HTTP/2 client keeps a write buffer per streaming request sized by the peer's `MaxReadFrameSize` (512 KB at the 1 MB default). The relay listener now announces 16 KB.
- The test dialed the terminals while the stopped gw2 was still in the 45 s online window, so about half the tickets went to gw2 and timed out; it now waits until gw1 is the only online instance. It also read the stream counts after ending the hold (a canceled `Read` closes the terminal) and failed on the absent `reason="limit"` series when nothing was rejected.

### L5 run history

Every L5 run of 2026-11-25, in order. Host A: 2 vCPU Intel Xeon (Skylake), 3.7 GiB RAM, Ubuntu 26.04.1, kernel 7.0.0-44, Docker 29.1.3, Compose 2.40.3, Go 1.27.4; the harness runs on the same 2 vCPU. Host B: the host of "L5 stand and results". Base commit 37b31fd; "fix" names the change of "Found by the first L5 runs" the run already had.

| # | Host | Run | Fixes in | AgentExec | Relays | Exit |
|---|---|---|---|---|---|---|
| 1 | A | `make load LOAD_TESTS=L5` | none | 14 of 10 000 failed (`ok` with empty output), 10 000 answered and recorded, 1000/min, p99 859ms; RSS max gw1 53.8, gw2 54.3, server1 172.5, server2 83.8 MB (PASS) | FAIL: `Condition never satisfied` on the relay stream counts; this test version printed no counts | 1 |
| 2 | A | `make load LOAD_TESTS=L5` | ssh_exec status | 30 of 10 000 failed, now `error`, exit 1, `Connection to target failed`; 999/min, p99 967ms; RSS PASS | FAIL: relay streams server2 3, server1 3 of 500 | 1 |
| 3 | A | Relays only | ssh_exec status | not run | FAIL: server2 4, server1 4 of 500; tunnel streams server2 0, server1 1 | 1 |
| 4 | A | Relays only, metrics every second | ssh_exec status | not run | 500 slots taken on server2 within 6 s; 249 streams opened, 251 `werbot_relay_rejected_total{reason="timeout"}` 10 s later; the 249 closed by the ping timeout at 60 s (the test did not read before the hold) | 1 |
| 5 | A | Relays only, two more runs | ssh_exec status | not run | 259 and 251 streams 12 s after the first stream; gw1 held 259 target SSH connections and 2 tunnel connections | 1 |
| 6 | A | Relays only, per-ticket trace (not committed) | ssh_exec status | not run | server2 sent 500 `werbot_stream_open`, server1 received 500, 233 were for gw1's instance and all 233 opened; the other 267 named gw2's instance, stopped but still in the 45 s online window | 1 |
| 7 | B | `make load LOAD_TESTS=L5` | ssh_exec status | 0 of 10 000 failed, 10 000 answered and recorded, 1000/min, p99 53ms; RSS max gw1 64.3, gw2 63.6, server1 168.9, server2 94.7 MB (PASS) | FAIL: server2 2, server1 2 of 500 | 2 |
| 8 | B | Relays only | + online window | not run | 500 / 500 streams, 0 broken; failed reading the absent `reason="limit"` series | 1 |
| 9 | B | `make load LOAD_TESTS=L5` | + absent series | 0 of 10 000 failed, p99 52ms; RSS max gw1 62.8, gw2 63.3, server1 169.9, server2 93.4 MB (PASS) | streams after the hold 381 / 380 (FAIL, read after the hold ended), 0 broken, 0 limit rejects; RSS gw1 214.4 MB (budget 328.0), server1 406.5 MB (budget 332.1, 7 of 32 samples over, FAIL), server2 124.6 MB | 2 |
| 10 | B | Relays only, heap profile (not committed) | + read before release | not run | 500 / 500, 0 broken, 0 limit rejects; RSS gw1 207.4 MB, server1 415.4 MB (14 of 34 samples over, FAIL), server2 117.2 MB | 1 |
| 11 | B | `make load LOAD_TESTS=L5` | + relay `MaxReadFrameSize` | see "L5 stand and results" | see "L5 stand and results" | 0 |

Run 10 heap profile, 40 s into the hold with 500 bridges:

| Replica | Heap in use | Largest holder | Goroutines | VmRSS |
|---|---|---|---|---|
| server1 (500 bridges) | 175.9 MB | 159.8 MB (90.8 %) `net/http/internal/http2.(*clientStream).writeRequestBody` | 1 573 | 289.5 MB |
| server2 (500 browser streams) | 15.0 MB | 2.6 MB `runtime.mallocgc` | 2 080 | not taken |

The Go HTTP/2 client sizes the write buffer of a streaming request body by the peer's `MaxReadFrameSize`, capped at 512 KB (`frameScratchBufferLen`). With the relay listener at 16 KB, server1 RSS fell from 406–415 MB to 259.5 MB at 500 bridges.

A side check ruled out the client stream limit: a Go 1.27.4 HTTP/2 client with the tunnel's transport settings against a default Go server (250 concurrent streams a connection) reached 500 of 500 long-lived streaming requests started 5 ms apart; it opens a second connection.

### Exec decision at 10 000 bindings (known limit)

The classifier and policy decision of an `ssh_exec` (analysis, path rules, `Decide`) has no stand test. `TestExecDecisionP99` (`internal/gateway`, run alone) holds p99 ≤ 5 ms at the budget snapshot: 1 000 resources and bindings, 100 command rules, 100 path rules of 4 globs, 10 custom policies. `BenchmarkExecDecisionAtL2Scale` measures the L2 scale (10 000 resources and bindings, 200 command rules, half with an approval, 100 path rules of 4 globs, 5 custom policies, 50 grants, 10 locks, 100 agents). It reports p50 and p99 and never fails on latency. `go test ./...` and CI do not run it. Run it by hand (about 35 s):

```sh
go test -run '^$' -bench '^BenchmarkExecDecisionAtL2Scale$' -benchtime 1x ./internal/gateway/
```

The cost grows with the number of bindings, so at 10 000 bindings the 5 ms p99 budget does not hold. Development machine (macOS, 12 cores, other load running), 2 000 runs after 100 warm-up runs:

| Request | p50 at 1 000 bindings | p99 at 1 000 bindings | p50 at 10 000 bindings | p99 at 10 000 bindings |
|---|---|---|---|---|
| person, `benchCommand` | 0.43 ms | 0.8–1.4 ms | 3.0–3.7 ms | 8.5–8.9 ms |
| person, 100-path command | 0.69 ms | 1.1–1.2 ms | 3.5–4.3 ms | 8.7–9.5 ms |
| agent (two passes), `benchCommand` | 0.58 ms | 1.0–1.1 ms | 3.7–4.3 ms | 8.8–10.4 ms |
| agent (two passes), 100-path command | 0.91 ms | 1.4 ms | 4.2 ms | 10.1–11.4 ms |

Owner decision O1: the gate stays at 1 000 bindings. Splitting the policies per resource is phase 3. [docs/scaling.md](../../docs/scaling.md#resources) lists it as a known limit.

## L6: phase-3 budgets

`make load LOAD_TESTS=L6`. One stand with the phase-3 targets (`test/targets/phase3.yaml`, `SetupPhase3`), four subtests; each sets up what it needs, so any one runs alone (`go test -tags load -run 'TestL6/<name>'`).
The database targets have fixed addresses on the stand's public network (`10.231.0.51`–`.53`): the direct baseline, so Linux only.
Smaller run: `LOAD_ARGS='-load.l6-samples=1000 -load.l6-sessions=10 -load.l6-events=100000'`.

| Load | Metric | Criterion |
|---|---|---|
| L6 | prod-db, prod-mysql: repeated and prepared added p50 / p99 | ≤ 0.1 / 0.5 ms |
| L6 | prod-redis: repeated `GET` added p50 / p99 | ≤ 0.1 / 0.5 ms |
| L6 | prod-db, prod-mysql: new text added p99 | ≤ 2 ms |
| L6 | prod-db: stream (Werbot / direct) | ≥ 90 % |
| L6 | prod-mysql, prod-redis: stream (Werbot / tcp) | ≥ 90 % of a `tcp` resource to the same target in the same run |
| L6 | connect added p99 (each database) | ≤ 30 ms |
| L6 | OpenBao kv get p99 (precondition) | ≤ 20 ms, else `VaultConnect` skips |
| L6 | vault-db connect added p99 (over direct) | ≤ 30 ms |
| L6 | remote db_query added p99 (warm run, nginx affinity) | ≤ 10 ms |
| L6 | export rate (one sink) | ≥ 2000 events/s |
| L6 | background operations failed | 0 |
| L6 | RSS gw1 / gw2 | ≤ budget + 700 MiB (parser) |
| L6 | RSS server1 / server2 | ≤ budget |

- `DatabaseOverhead`: alice's sessions use a `direct-tcpip` channel per session, as `werbot connect`. The repeated, prepared, new-text and connect rows dial gw1's SSH entry straight (`10.231.0.21:2222` with the PROXY protocol header nginx would send, naming the harness); the nginx hop is covered by the cluster scenarios (owner decision 2026-12-02). The stream rows and the background sessions go through nginx `:2201` to gw1. The direct session goes from the same host to the target's public address as the primary account. Alice gets a query rule on the three databases (`l6-query-rule`, deny `destructive`) and the test waits until gw1 refuses a destructive statement, so no operation takes the fast path and a new text is fully parsed. Cleanup deletes the rule; the other subtests run without it. `-load.l6-sessions` background sessions per database (each its own SSH connection to gw1) run a repeated operation 20 times a second during the whole subtest. Rows: repeated `SELECT 1` / `GET order:1`, prepared `SELECT $1` / `SELECT ?`, a new text `SELECT <n>` never sent before, the stream (100 000 rows of 1 KiB; a 64 MiB Redis value), the connect.
- Stream baselines: prod-db is held to the direct read (13 §4.1). prod-mysql and prod-redis are held to a `tcp` resource (`prod-mysql-tcp`, `prod-redis-tcp`) created for the row on the same pool to the same host (`mysqltarget:3306`, `redistarget:6379`) and read the same way: through nginx `:2201` and gw1 over a `direct-tcpip` channel, with the primary account. The tcp connector copies each way, so the row is what the database connector adds over Werbot's SSH transport (owner decisions 2026-12-02, after O7 and preflight 26: Ruling L6-a). The connectors' own ratio to direct is `make bench-hot`.
  - Redis: a relay without SSH is not the reference. On the 8 vCPU stand host, `x/crypto/ssh` with a plain copy behind it and no Werbot code carries 0.46–0.48 of a plain relay (best cipher, `aes128-gcm`, about 870 MB/s), while the Redis connector alone keeps 1.9 of it (`TestHotPathRedis`).
  - MySQL: direct is not the reference on a shared host. mysqld is the bound (one core at 100 % in both reads) and runs the same instructions per MB, but at 10–20 % lower IPC while the Werbot read's client, gw1 and nginx take about 5 more cores of the same host; pinning mysqld to its own vCPU did not change it. Werbot against direct landed at 81.6–92.6 % per attempt over four runs; the connector alone keeps 0.93–0.97 of direct (`TestHotPathMySQL`), and gw1 spends about 70 % of its CPU in the kernel's network path and 8 % in SSH encryption, the relay itself barely shows.
  - Every stream row prints direct, tcp where used, and Werbot in MB/s.
- Method, as `make bench-hot`: direct and Werbot operations interleaved, 200 warm-up pairs, then `-load.l6-samples` measured pairs (200 for connects); added = Werbot's percentile − direct's (nearest rank); best of three attempts (`hotpath.Attempts`; the first within budget), and every result row names its attempt (`attempt k of 3`). A stream attempt compares the median of 5 interleaved reads after one warm-up. A failed or refused operation fails the test: it is never a fast sample.
- `VaultConnect`: 200 kv gets of the vault-db secret from the harness (published port), p99 ≤ 20 ms, else the subtest skips (a slow OpenBao is the stand, not Werbot). A skip is not a pass: rerun until the precondition holds and the row passes before the tag. Then connects to vault-db straight to gw1's SSH entry (password from OpenBao; the test checks it logs in as `vault_app`) against direct connects to the same target as `vault_app`: the added p99 is over the database's own handshake (13 §4.1).
- `RemoteDBQueryWarm`: a remote MCP client (MCP token of the stand's CIMD client) calls `db_query` `SELECT 1` on prod-db through nginx, where `/mcp` is hashed by `Authorization` to one replica (`test/cluster/nginx.conf`), against the same query on a direct session. Every call must answer `ok`. `/mcp` allows 600 requests a minute per client session (every POST, `initialize` included), so the test starts a new run (a new MCP token: a new client session) every 590 calls and warms its session with 50 unmeasured calls: every measured call is a repeated call in a warm run, within the product's limit, which stays as shipped. A run is also below the 1 000 tool calls of `MaxToolCallsPerRun`; the token endpoint allows 60 tokens a minute per IP, far above the rotation rate.
- `ExportThroughput`: `-load.l6-events` audit events (`resource.update`) are inserted by SQL, 1 000 a transaction, behind a disabled OCSF webhook sink; the sink is enabled and the receiver of the test process (TLS, stand CA) answers at once. Every event must arrive; the rate is the events over the time from the first to the last delivery seen (polled every 100 ms, reading only the deliveries since the last poll, plus one poll: a lower bound).
- RSS as in "How it is measured"; the gateway budget adds the 700 MiB ceiling of the SQL parser (docs/scaling.md, preflight 26: C28). A miss of a budget goes to the owner stage with a profile; the thresholds are not raised.

### L6 stand and results

Release-gate run of 2026-12-02 ([release-v1.md](../../docs/maintainers/release-v1.md) step 4.1), one `make load` with L5: host, commit and command in [L5 stand and results](#l5-stand-and-results). Default profile (`-load.l6-samples=5000`, `-load.l6-sessions=50`, `-load.l6-events=600000`). All rows PASS on attempt 1 of 3, no skip, exit code 0.

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L6 | prod-db repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.082 / 0.136 ms | PASS |
| L6 | prod-db prepared added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.084 / 0.151 ms | PASS |
| L6 | prod-db new text added p99 | ≤ 2 ms | 0.234 ms | PASS |
| L6 | prod-db stream (Werbot / direct) | ≥ 90 % | 113.5 % (direct 430, Werbot 488 MB/s) | PASS |
| L6 | prod-db connect added p99 | ≤ 30 ms | 8.870 ms | PASS |
| L6 | prod-mysql repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.070 / 0.141 ms | PASS |
| L6 | prod-mysql prepared added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.071 / 0.148 ms | PASS |
| L6 | prod-mysql new text added p99 | ≤ 2 ms | 0.166 ms | PASS |
| L6 | prod-mysql stream (Werbot / tcp) | ≥ 90 % | 100.9 % (direct 247, tcp 223, Werbot 225 MB/s) | PASS |
| L6 | prod-mysql connect added p99 | ≤ 30 ms | 8.302 ms | PASS |
| L6 | prod-redis repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.096 / 0.348 ms | PASS |
| L6 | prod-redis stream (Werbot / tcp) | ≥ 90 % | 107.2 % (direct 2421, tcp 579, Werbot 621 MB/s) | PASS |
| L6 | prod-redis connect added p99 | ≤ 30 ms | 7.745 ms | PASS |
| L6 | background operations failed (50 sessions × 3 at 20/s) | 0 | 0 of 108983 | PASS |
| L6 | RSS gw1 / gw2 | ≤ budget | max 386.8 / 332.3 MB, budget 972.4 / 934.0 MB; 0 of 7 samples over | PASS |
| L6 | RSS server1 / server2 (DatabaseOverhead) | ≤ budget | max 195.3 / 99.2 MB, budget 300.1 MB; 0 of 7 samples over | PASS |
| L6 | OpenBao kv get p99 (precondition) | ≤ 20 ms | 0.961 ms | PASS |
| L6 | vault-db connect added p99 (over direct) | ≤ 30 ms | 10.638 ms | PASS |
| L6 | remote db_query added p99 (warm run, nginx affinity) | ≤ 10 ms | 5.601 ms | PASS |
| L6 | export: events delivered | 600000 | 600000 of 600000 | PASS |
| L6 | export rate (one sink) | ≥ 2000 events/s | 9019 events/s | PASS |
| L6 | RSS server1 / server2 (ExportThroughput) | ≤ budget | max 112.9 / 108.8 MB, budget 300.6 / 300.5 MB; 0 of 14 samples over | PASS |

The first full-profile run of the day, on 05cb09de with the same host and command, failed two stream rows held to the old references: prod-mysql 89.3 % of direct (attempt 3 of 3) and prod-redis 45.2 % of a relay without SSH; every other L5 and L6 row passed. The profiles under "Stream baselines" above led to the tcp references (owner decisions 2026-12-02); the thresholds are unchanged.

Trial run on the owner's Linux host (owner decision O2) with a reduced profile, before the stream references changed:

| Field | Value |
|---|---|
| Date | 2026-12-02 |
| Werbot commit | 0c6926ff |
| Host | 8 vCPU, 30 GiB RAM, dedicated to the load stand |
| OS | Ubuntu 26.04 |
| Docker, Compose, Go | 29.10.1, 5.8.1, 1.27.4 |
| Command | `make load LOAD_TESTS=L6 LOAD_ARGS='-load.l6-samples=1000 -load.l6-sessions=10 -load.l6-events=100000'` |

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L6 | prod-db repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.092 / 0.132 ms | PASS |
| L6 | prod-db prepared added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.097 / 0.149 ms | PASS |
| L6 | prod-db new text added p99 | ≤ 2 ms | 0.276 ms | PASS |
| L6 | prod-db stream (Werbot / direct) | ≥ 90 % | 105.5 % (direct 424, Werbot 448 MB/s) | PASS |
| L6 | prod-db connect added p99 | ≤ 30 ms | 8.276 ms | PASS |
| L6 | prod-mysql repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.083 / 0.195 ms | PASS |
| L6 | prod-mysql prepared added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.081 / 0.129 ms | PASS |
| L6 | prod-mysql new text added p99 | ≤ 2 ms | 0.130 ms | PASS |
| L6 | prod-mysql stream (Werbot / direct) | ≥ 90 % | 90.8 % (direct 286, Werbot 260 MB/s) | PASS |
| L6 | prod-mysql connect added p99 | ≤ 30 ms | 9.306 ms | PASS |
| L6 | prod-redis repeated added p50 / p99 | ≤ 0.100 / 0.500 ms | 0.112 / 0.235 ms | FAIL |
| L6 | prod-redis stream (Werbot / relay) | ≥ 90 % | 64.7 % (direct 1453, relay 1020, Werbot 660 MB/s) | FAIL |
| L6 | prod-redis connect added p99 | ≤ 30 ms | 10.616 ms | PASS |
| L6 | background operations failed (10 sessions × 3) | 0 | 0 of 17218 | PASS |
| L6 | RSS gw1 / gw2 | ≤ budget | max 348.3 / 333.0 MB, budget 941.7 / 934.0 MB | PASS |
| L6 | RSS server1 / server2 | ≤ budget | max 201.6 / 104.0 MB, budget 300.1 MB | PASS |
| L6 | OpenBao kv get p99 (precondition) | ≤ 20 ms | 0.940 ms | PASS |
| L6 | vault-db connect added p99 (over direct) | ≤ 30 ms | 9.757 ms | PASS |
| L6 | remote db_query added p99 (warm run) | ≤ 10 ms | 6.435 ms | PASS |
| L6 | export rate (one sink), 100 000 events | ≥ 2000 events/s | 9537 events/s, all delivered | PASS |

The two prod-redis misses of this trial were closed by the release-gate run above (the stream row now held to a tcp resource; the repeated row passed), thresholds unchanged. A profile of gw1 (stage 26) puts them on the SSH entry, not the redis connector: one SSH session moves about 650 MB/s (write syscalls and AES-GCM per packet of at most 32 KiB), and a plain `tcp` resource through the same entry reaches the same share. The mysql stream row sits at the edge of run-to-run noise (87–101 % across runs).

### L6 on an Intel host

`TestL6/DatabaseOverhead` on 2026-12-24, one run after the other with nothing else running. The thresholds are for the release-gate host; on this one the same rows miss them on v1.2.0 and on later commits, so compare a commit with v1.2.0 on the same host and not with the threshold.

| Field | Value |
|---|---|
| Werbot commits | v1.2.0 (two runs), dbc40901 (three), 69271b56 (two, and one of the whole L6) |
| Host | 8 vCPU Intel Xeon Platinum 8358 (KVM), 31 GiB RAM |
| OS, kernel | Ubuntu 24.04.5 LTS, 6.8.0-155-generic |
| Docker, Compose, Go | 29.1.3, 5.5.0, 1.27.5 |
| Command | `make load LOAD_TESTS=L6/DatabaseOverhead`, default profile |

| Metric | Criterion | v1.2.0 | dbc40901 | 69271b56 |
|---|---|---|---|---|
| prod-db stream (Werbot / direct) | ≥ 90 % | 64.4–67.5 % | 63.1–67.0 % | 63.6–67.8 % |
| prod-db repeated added p50 | ≤ 0.100 ms | 0.118–0.120 ms | 0.122–0.136 ms | 0.120–0.129 ms |
| prod-db prepared added p50 | ≤ 0.100 ms | 0.122–0.128 ms | 0.125–0.128 ms | 0.126–0.129 ms |
| prod-mysql repeated added p50 | ≤ 0.100 ms | 0.112–0.119 ms | 0.116–0.118 ms | 0.111–0.122 ms |
| prod-mysql prepared added p50 | ≤ 0.100 ms | 0.106–0.107 ms | 0.110–0.114 ms | 0.111–0.119 ms |
| prod-mysql stream (Werbot / tcp) | ≥ 90 % | 100.8–103.0 % | 99.9–105.6 % | 101.3–105.2 % |
| prod-redis repeated added p50 | ≤ 0.100 ms | 0.121–0.155 ms | 0.120–0.163 ms | 0.126–0.159 ms |
| prod-redis repeated added p99 | ≤ 0.500 ms | 0.490–0.551 ms | 0.354–0.461 ms | 0.405–0.540 ms |
| prod-redis stream (Werbot / tcp) | ≥ 90 % | 105.2–110.5 % | 97.7–107.7 % | 104.1–108.5 % |

The direct prod-db stream is no slower here (481–512 MB/s) than on the release-gate host, Werbot's is (314–334 against 488 MB/s). The cause was not profiled.

## Apps: https front

`make load LOAD_TESTS=Apps`. The stand adds `test/targets/apps.yaml` (the https front `:8443` of the gateways and an upstream; only for this test). One gateway instance holds `-load.app-sessions` http sessions (default 1000, one app login each) and serves `-load.app-rate` requests a second (default 2000) for `-load.app-duration` (default 1m), once straight to the upstream and once through the front.

| Load | Metric | Criterion |
|---|---|---|
| Apps | failed requests | 0 |
| Apps | p99 of the first request after 1m idle | reference |
| Apps | added p99 at 2000 req/s, 1000 sessions | ≤ 5 ms |
| Apps | gateway RSS | ≤ 200 MB + 256 kB a session (456 MB at 1000) |

The sessions are idle during the direct run. After 30 seconds without a request a session waits for its check on the server, so every session sends one request before the measured run. The reference row shows how long these requests take; the 5 ms budget covers sessions in use.

### Apps stand and results

Runs of 2026-12-22, default profile. Host: 8 vCPU Intel Xeon Platinum 8358, 31 GiB RAM, Ubuntu 24.04.5, kernel 6.8.0-155-generic, Docker 29.1.3, Compose 5.5.0, Go 1.27.5. No request failed in any run. 35858905 is the commit before the gateway checks site sessions ahead of time (c2093599); it ran with the same test, between the runs of 666b3b68.

| Commit | Added p99 | First request after 1m idle, p99 | Gateway RSS after load | Pass |
|---|---|---|---|---|
| 666b3b68 | 4.161 ms | 109.757 ms | 281.4 MB | PASS |
| 666b3b68 | 4.075 ms | 56.798 ms | 278.9 MB | PASS |
| 666b3b68 | 4.550 ms | 505.033 ms | 312.4 MB | PASS |
| 666b3b68 | 4.296 ms | 88.995 ms | 275.5 MB | PASS |
| 666b3b68 | 4.181 ms | 82.571 ms | 285.8 MB | PASS |
| 35858905 | 5.320 ms | 58.070 ms | 272.8 MB | FAIL (p99) |
| 35858905 | 6.988 ms | 79.516 ms | 292.9 MB | FAIL (p99) |

The test makes all 1000 sessions come back within half a second, so the reference row is the latency of 1000 checks at once.

Run of 2026-12-18 (finished 16:33 UTC), default profile, exit code 0, with the first requests after the idle time still inside the measured run. Host: 8 vCPU AMD EPYC-Milan, 30 GiB RAM, kernel 7.0.0-48-generic, Docker 29.1.3, Compose 2.40.3, Go 1.27.5. Command: `ulimit -n 65536; make load LOAD_TESTS=Apps`.

| Run | Commit | Failed requests | Added p99 (direct / front) | Gateway RSS (start / after open / after load) | Pass |
|---|---|---|---|---|---|
| 1 | ed499a2a | 0 | 4.847 ms | max 642.9 MB | FAIL (RSS) |
| 2 | a build between the two (not committed) | 0 | 4.896 ms | max 264.8 MB | PASS |
| 3 | f2c4dcf1 | 0 (0 direct, 0 through the front) | 4.934 ms (0.452 / 5.386 ms) | 63.9 / 151.1 / 267.6 MB | PASS |

Run 1 missed the RSS budget: the database guard of each gateway session allocated a 1024-entry channel of values, about 393 kB a session. The channel now holds pointers (8bb5fc24).

## Stand

| Field | Value |
|---|---|
| Date | 2026-11-18 (run started 18:10 UTC) |
| Werbot commit | 69e69c8 |
| Host | 2 vCPU Intel Xeon (Skylake, IBRS, no TSX), 3.7 GiB RAM, 38 GB disk (4.6 GB free) |
| OS, kernel | Ubuntu 22.04.5 LTS, 5.15.0-160-generic |
| Docker, Compose, Go | 29.8.0, 5.5.1, 1.27.4 |
| Shared host | other services run on it; the harness runs on the same 2 vCPU as the stand |
| Command | `make load LOAD_ARGS='-load.sessions=300 -load.rate=75 -load.duration=5m -load.tcp=150 -load.udp=30 -load.instances=200 -load.resources=2000 -load.idle=5m'` |

## Results

Host-scaled profile (see Notes). All rows PASS, exit code 0.

| Load | Metric | Criterion | Result | Pass |
|---|---|---|---|---|
| L1 | mix ramp (TCP and UDP echoed once) | reference | 2s | PASS |
| L1 | errors (300 SSH sessions) | 0 | 0 | PASS |
| L1 | TCP via werbot connect: errors | 0 | 0 of 150, 0 silent, 47.0 MB echoed | PASS |
| L1 | UDP via werbot connect: errors | 0 | 0 of 30, 0 silent, 0.6 MB echoed | PASS |
| L1 | connect p99 | ≤ 1 s | 329ms | PASS |
| L1 | spool drained, sessions ended, recordings finished | ≤ 5m, 300 each | 5s, 300 ended, 300 finished | PASS |
| L1 | recordings verified | all 300 | 300 | PASS |
| L1 | RSS gw1 | ≤ budget | max 138.6 MB, budget 280.6 MB at 315 active; 0 of 63 samples over | PASS |
| L1 | RSS gw2 | ≤ budget | max 109.5 MB, budget 203.8 MB at 15 active; 0 of 63 samples over | PASS |
| L1 | RSS server1 | ≤ budget | max 167.2 MB, budget 300.1 MB at 1 active; 0 of 63 samples over | PASS |
| L1 | RSS server2 | ≤ budget | max 50.5 MB, budget 300.1 MB at 1 active; 0 of 63 samples over | PASS |
| L1 | Postgres connections server1 / server2 | ≤ 22 | max 14 / 10 | PASS |
| L1 | slow statements (≥ 250 ms) | reference | 0 | PASS |
| L2 | first snapshot (200 instances) | all 200 ≤ 2m | 200 of 200 | PASS |
| L2 | first snapshot p99 | reference | 1.08s | PASS |
| L2 | werbot_tunnel_streams server1 + server2 | 202 | 102 + 100 | PASS |
| L2 | new version received | all 200 ≤ 30s | 200 of 200 | PASS |
| L2 | new version p99 (200 instances, 2 000 resources) | ≤ 5 s | 2.731s | PASS |
| L2 | version max | reference | 2.736s | PASS |
| L2 | snapshot size | reference | 1.0 MB | PASS |
| L2 | RSS server1 | reference | max 194.5 MB, budget 306.5 MB at 102 active; 0 of 3 samples over | PASS |
| L2 | RSS server2 | reference | max 219.5 MB, budget 306.4 MB at 100 active; 0 of 3 samples over | PASS |
| L2 | slow statements (≥ 250 ms) | reference | 37 | PASS |
| L3 | broken sessions | 0 | 0 | PASS |
| L3 | kill server1: werbot_tunnel_streams(server2) = 2 | reference | 700ms | PASS |
| L3 | recordings verified | reference | 300 of 300 | PASS |
| L4 | gw1 / gw2 peak sessions_active | 150 each | 150 / 150 | PASS |
| L4 | RSS gw1 (150 idle sessions) | ≤ budget | max 68.5 MB, budget 238.4 MB at 150 active; 0 of 61 samples over | PASS |
| L4 | RSS gw2 (150 idle sessions) | ≤ budget | max 67.7 MB, budget 238.4 MB at 150 active; 0 of 61 samples over | PASS |
| L4 | errors | reference | 0 | PASS |
| L4 | gateway listeners gw1 / gw2 | 2222, 9090 only | 2222 9090 / 2222 9090 | PASS |

L4 ran 150 idle sessions per gateway (300 in total), not 2 500 each; the budget grows with the session count (100 MB + 600 kB × sessions: 1.6 GB at 2 500, calculated).
L1/L3 ran 300 sessions at 75/s for 5 minutes, with a mix of 150 TCP connections and 30 UDP bindings. L2 ran 200 instances with 2 000 resources, not 10 000.

## Notes

- Host-scaled profile (owner decision O4): the default profile (5 000 sessions at 100/s, 500 TCP + 100 UDP, 200 instances, 10 000 resources) does not fit this host. The run uses the command in the Stand table. The criteria are unchanged: budgets and thresholds are not weakened.
- Default profile hardware: roughly 16 cores (steady-state estimate of about 3 ms CPU per session-second). Run it on reference-class hardware, or put the harness on a second machine.
- Harness co-location: the harness runs on the same 2 vCPU as the stand, about 25–30 % of burst CPU, so these numbers are conservative for the product.
- Connect knee on this host (L1 connect p99 ≤ 1 s, no mix): before the stage 7a optimizations (a024993) 30–35 connects/s (50/s gave p99 2.584 s, FAIL). After Tasks 14–17: 50/s gave 79–116 ms; 75/s with 200 sessions gave 141 ms (PASS); 100/s with 300 sessions gave 2.666 s (FAIL; 1.815 s FAIL with the 150/30 mix). The knee is now 75–100/s.
- CPU per connect: about 50–60 ms before, about 27 ms after (gateway 9, harness 8, server 4, Postgres 4, nginx 2).
- L2 before/after (200 instances, 2 000 resources, 1.0 MB snapshot): version p99 5.065 s (FAIL) before Task 18, 2.6–2.96 s (PASS) after. First snapshot p99 21.1 s before, about 1.1–1.3 s after. Changes: JIT off, org parts built once per refresh, concurrent pool builds, gzip once per snapshot, Connect shares an in-flight build.
- Mix before ramp: the L1 mix reaches steady state (every TCP connection and UDP binding echoed once) before the measured SSH ramp, and runs the whole L1. A timeout is a FAIL row.
- Bridge dial: on Linux the harness dials nginx on its bridge address, which skips docker-proxy.
- Load tests are Linux only; `make load` stops elsewhere.
