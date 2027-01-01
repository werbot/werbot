# Kubernetes commands, copies and the journal

What a [cluster](kubernetes.md) session runs and records: `kubectl exec`, `attach`, `cp` and `port-forward`, the rules and approvals that hold for them, the journal of API requests and the masking of answers.

## Commands

Each `kubectl exec` and `attach` is a session of its own inside the cluster session, with its own recording. It takes a session slot of the gateway while the command runs; over [`werbot connect`](kubernetes.md#werbot-connect) that makes two with the slot of the connection. The client may use a WebSocket (`v5.channel.k8s.io` or `v4.channel.k8s.io`) or SPDY/3.1 (`v4.channel.k8s.io`). The gateway speaks SPDY to the API server with `POST`, so a user needs `create` on `pods/exec` and `pods/attach` on every cluster version. A command cannot run without a recording and needs a writable spool. The gateway also [limits how many commands run at once](scaling.md#resources), by its memory.

The session is of kind `terminal` with `-t` and `exec` without it. The recording holds the output, the typed input of `-i` and the terminal sizes, and the exit code is on the session. Typed secrets are in the recording. Data sent with `exec -i` is recorded too: it is [no faster than the upload](gateway.md#long-transfers) of the recording.

The session page of the cluster lists its commands under **Child sessions**, and each links its **Parent**. `session.start` carries `parent_id`. Terminating one command ends only that command; terminating the parent ends its commands. When the gateway is back after more than about 2 minutes without a link to the server, a new command in a cluster session that still runs can be refused for a moment with `the session has ended, run the command again`, until the server has worked through the first heartbeat of the gateway ([failure-modes.md](failure-modes.md#a-gateway-without-a-link-to-the-server)). A refused command is a `session.deny` whose target is `<namespace>/<pod>/<container>` and then the command.

A command that passes no input and no output for its idle limit ends. The limit is the resource's `idle_timeout`, else `WERBOT_GATEWAY_IDLE_TIMEOUT` (5 minutes by default), not the hour of the cluster session. An open command keeps the cluster session from idling out, not from reaching its maximum duration. On `exec` and `attach` the gateway sends an empty message every 15 seconds, so that balancers on the way do not close the connection. What happens to a command of a stopped `werbot connect` client: [gateway.md](gateway.md#channel-checks). Do not set `DEBUG` in the environment of a gateway: the SPDY library then writes lines about its frames to the log.

## Rules and approvals

[Command rules, folder rules](policies.md), terminal rules and command approvals hold for the command of `kubectl exec`, as for `ssh`. They do not apply to API requests. The gateway reads the argument vector as a shell would and quotes what a shell would read as more, so `A=b` as the first word is a program named `A=b`, not a variable. Custom Cedar policies see `context.kind` `exec` or `terminal`.

A command that arrives inside an object (`kubectl run`, `kubectl debug`, a Job, any pod spec) gets no command rule, no approval and no recording: only the [journal](#journal) has the request. An `attach` to such a pod (`kubectl run -it`) records what passes through it, not the command of the spec. If your rules must hold for everything a user runs, then in the cluster's RBAC give these users and their [groups](kubernetes.md#groups) no right to create or change pods, workloads such as Jobs and Deployments, or `pods/ephemeralcontainers`.

- **Terminals.** `exec -t` is decided as `ssh -t host cmd`: a [terminal rule](policies.md#command-console) that denies shells or demands the console refuses it with `werbot: exec denied: an interactive shell is not allowed: a rule closes terminals on this cluster`, before anyone is asked for an approval.
- **Interactive shells are not checked line by line.** Close them with a terminal rule. A shell without `-t` that reads its commands from input (`sh`, `bash -s`, `python3 -`) is only `opaque`: rules on `opaque` hold for it. `sh -c '…'` has the classes of its script.
- **`attach`** has no command. With `-t`, terminal rules and rules on `opaque` apply; without it, rules on `opaque` only. A class rule with the pattern `attach` applies too.
- **`cp`** runs `tar`, so a rule that denies `tar` denies the copy, in both directions, and the client reads `werbot: copy denied: <message>`.
- **Running commands** are checked again on each new policy snapshot: a new `deny` rule ends one, and a new terminal rule ends a terminal. A new approval rule does not.

An approver reads for example `exec in namespace "default", pod "web", container "app", without a terminal, without input: rm /x`. Without a container the text says `container not named, the default one`, and an `attach` reads `attach to …`. The approval serves only this exact text: another pod, container, terminal or input flag or command asks again, and a person is asked each time. The user sees `Waiting for approval <id>, timeout 5m` and the link on the error output, or on the output with `-t`. Nothing reaches the cluster until the approval.

One `kubectl cp` can ask more than once: a copy into a pod runs `test -d` and then `tar`, and with `--retries` each retry of a copy out of a pod is a new command. Over WebSocket, `kubectl` 1.37.4 gives the `test -d` 30 seconds. Then it prints `error: context deadline exceeded`, shows no link and never runs `tar`: nothing is copied, and a later approval has no effect. `kubectl` 1.30.14 waits, but shows only the link of the `tar`, so the user sees nothing while the first request waits. Other versions were not measured. Approve the `test -d` within 30 seconds, or ask only for what writes: an approval rule on the class `write` asks for the `tar` and not for the `test -d`, which only reads. A [folder rule](#folder-rules-on-a-cluster) can still ask for the `test -d`.

**Test a command** reads what you type as a shell would and takes no working directory for a cluster. `kubectl exec pod -- A=b id` runs a program named `A=b`, while the test reads `A=b id` as `id` with a variable: test `sh -c 'A=b id'` for the second.

AI agents cannot run commands in a cluster.

### Folder rules on a cluster

Nobody knows the home folder or the working folder in a container, so a rule with `~` never holds for an absolute path: a rule on `~/.config/**` does not cover `/root/.config/x`. Name the absolute folder as well. A `deny` or `only` rule that applies refuses, an approval rule asks.

| Command | What folder rules do |
| --- | --- |
| `ls /srv`, `test -d /srv`, `df /srv` | Check the path. |
| `ls`, `pwd` | They read the working folder: every rule of access `read` or `any` applies. |
| `cat notes`, `cat ~/x` | Every rule of access `read` or `any` applies. |
| `cat ../x`, `cat ~bob/x`, `cat $F` inside `sh -c` | Every rule applies. |
| `kubectl cp` with an absolute path in the pod | Check the path. |
| `kubectl cp` out of the pod, from a relative path | Every rule of access `read` or `any` applies. |
| `kubectl cp` into the pod, to a relative path | Every rule of access `write` or `any` applies. `kubectl` runs `test -d <path>` first, to which every rule applies. |
| `curl`, `wget`, `git`, `systemctl status x`, `which x` and others whose use of files is unknown, with an argument that is not a plain option | Every rule applies, also for a local `curl http://localhost/health`. |
| An option or a script that names another file (`tar -T list`, `find /a -newer b`, `sed 'r b'`, `sh script.sh`, an `awk` program that sets `ARGV`), or a name before a `-C` of `tar` | Every rule applies. |
| `echo x`, `id`, `ps aux`, `sleep 5` | Words that look like absolute paths count, as on a host. |
| A program Werbot does not know (`myapp x`) | Only words that look like paths are seen. Close these with a rule on `opaque`. |

Folder rules look at what the text of a command shows. They are no sandbox: a program can open files its command does not name. A rule on classes, such as `opaque`, is the firm limit.

A command with an unknown path is also `opaque`. So with a `deny` rule on `opaque`, `kubectl exec pod -- ls` is refused and `ls /srv` runs.

## Copies

`kubectl cp` runs `tar` in the pod. The gateway recognises its forms: `tar cf - <paths>`, `tar -xmf - [-C <dir>]` (with or without `--no-same-permissions --no-same-owner`) and, with `--retries`, `sh -c 'tar cf - <path> | tail -c+<n>'`. It does not record the files of such a copy. It hashes them: the line of the command in the journal of the cluster session has the size and `sha256` of the tar stream, and the command's own counters stay empty. A copy that ends with an exit code other than 0 has no hash and reads `the copy ended with exit code <n>`. A `--retries` script with a path that is neither quoted nor one plain word is recorded like any command. A resumed `--retries` copy can have no hash on its last part, because `kubectl` leaves once it has read the end of the archive.

Where file transfer is restricted, as under a PII output rule, these forms get `werbot: file transfer is restricted for this session`. Other ways to move a file are commands, and they are recorded. `mask_output` does not mask copies.

## Port-forward

A port-forward passes through and is not recorded. A user needs `get` or `create` on `pods/portforward`, as the client's method. The journal has a `stream_start` line and a `request` line at the end, with the bytes of both directions. It names the ports only when the request does: `kubectl` names them inside the stream, which the gateway does not read. On the https front these bytes are not in the counters of the session; over `werbot connect` they are counted once.

On the https front the pings of `kubectl` are no activity, so a forward that nobody uses ends at the idle limit of the cluster session (1 hour unless the resource sets one). Over `werbot connect` they count, so it stays until the maximum duration. A forward also ends when one side takes no data for 5 minutes while some waits for it, for example a process paused in a debugger: `kubectl` reports a lost connection and the line reads `werbot: port-forward closed: the client took no data` (or `the cluster`). A restriction on port forwarding answers `werbot: port forwarding is restricted for this session`.

## What kubectl reports when a command is cut

A command that the gateway cuts is an error for `kubectl exec`. When the command is terminated, access is revoked or the SSH connection of `werbot connect` drops, `exec` exits with code 1 over WebSocket and over SPDY (a terminate and a dropped connection measured with `kubectl` 1.30.14 and 1.37.4, a revoke with 1.37.4). The gateway cannot see an output that the cluster itself cuts and reports as a success. With a reason from the gateway it reads for example `error: werbot: session closed: terminated`. Without one, SPDY reads `error stream protocol error: unexpected end of JSON input in " "` and WebSocket `error reading from error stream: …`. Over `werbot connect`, do not expect a reason from `kubectl` when the whole cluster session ends and not only the command, for example after a revoke: its connection breaks off. `logs -f` and `port-forward` exit 1 too when they are cut by a terminate or a revoke. `kubectl get -w` exits 0 when its watch is cut; that depends on `kubectl` alone.

A command that the cluster reports as a success is an error too when an output broke off on the way: the client reads `werbot: the stream of the cluster broke`. An output that closes after the status without a break keeps exit code 0.

## Refusals

A session can have 32 `exec`, `attach` and `port-forward` streams open at once. All `kubectl` processes that use one token share that limit.

| Answer | Cause |
| --- | --- |
| `400 werbot: an exec needs a command` | An `exec` with an empty command. |
| `400 werbot: the command is too long to be recorded`, `… the name of the namespace, pod or container is too long to be recorded` | A command over 64 KiB, or `<namespace>/<pod>/<container>` over 300 bytes. |
| `400 werbot: the command is not valid UTF-8 text`, `… has a name kubernetes does not allow` | The record would not say what ran or where. |
| `400 werbot: an exec needs an upgrade to a WebSocket …`, `400 werbot: a port-forward needs an upgrade to SPDY/3.1 or to a WebSocket` | Another protocol. |
| `403 werbot: exec denied: <reason>` (`attach denied`, `copy denied`) | A rule (its message), `access denied`, `approval denied`, `the approval timed out`, `too many approval requests, try again in a minute`, `you have too many open sessions on this gateway, close some and try again` ([limit](gateway.md#readiness-shutdown-and-limits)), `a fresh second factor is required, run …`, `an interactive shell is not allowed: …`, `file transfer is not allowed in this session`, `PII masking is not supported for this command`, `the session has ended, run the command again`, or `exec is not supported by this gateway`. |
| `403 werbot: session closed: <reason>`, `werbot: the connection was closed`, `werbot: PII filter failed` | The command was cut: `terminated`, `access revoked`, `idle timeout`, `max duration`, `gateway shutdown`, `recording unavailable`, `policy stale`, or the client left. |
| `429 werbot: too many open exec, attach and port-forward streams in this session` | The limit above. |
| `503 werbot: exec denied: the gateway is busy, try again later` (`… not ready …`) | The session limit, the spool, or no server connection. |
| `503 werbot: exec denied: the server does not support exec yet, …`, `… a required module …` | An older server, or a pool without a module the session needs. |
| `503 werbot: too many commands run on this gateway, try again later` | The [memory for commands](scaling.md#resources) is used up. |
| `503 werbot: the stream of the cluster broke`, `503 werbot: kubernetes API unavailable …` | The cluster side. The command may have run. |

A refusal of the cluster reaches the client in the cluster's words; the journal has only the code and the reason, because the words may repeat the command or name an address.

## Journal

A cluster session is recorded as a query log ([databases.md](databases.md#query-log)). Each request has a line of kind `request`. A watch, `kubectl logs -f` and a followed node log (`containerLogs`) also get a line of kind `stream_start` when they begin, so they show while they still run. That line has no query, status or counts. A request that the https front refuses has no line, nor has one of a session the gateway refuses as a whole (an AI agent, or [`in_cluster`](kubernetes.md#modes) where the gateway may not use it).

| Key | Meaning |
| --- | --- |
| `command`, `method`, `host`, `path`, `query` | The request. The values of the query are masked. |
| `impersonated` | `user`, `uid` and `groups` it ran as. |
| `status`, `req_bytes`, `resp_bytes`, `duration_us` | The answer. `status` `403` with `decision` `allow` is the cluster's refusal. |
| `decision`, `error` | `decision` is `deny` when the gateway refused the request itself; `error` says what went wrong. `truncated`: the answer of the cluster broke off, or the client left or the session ended before the answer came. |
| `frames_out` | The events of a watch; not counted in a compressed answer. |
| `body` | The request body, only for JSON of at most 64 KiB. A larger body, YAML (server-side apply), protobuf and CBOR are left out. |

The line of an `exec` or `attach` keeps the container; the other values of the query, the command among them, are `***`. Its `status` is `101`, or the code of the refusal. The command itself is stored with its own session.

A line with `error` `truncated`, or with status `503`, does not say that the cluster did nothing: the request may have been carried out. Check the object, or the audit log of the cluster.

Answers are never written. In `body`, the values of keys that contain `password`, `secret`, `token` or `key` are masked (so `secretName` is too). The whole body is left out for a path with a `secrets` segment and for a body that holds a `Secret` or `SecretList`. The `kubectl.kubernetes.io/last-applied-configuration` annotation is dropped. A value that no key names as secret is kept: for example the `value` of an `env` entry of a pod, or the `value` of a JSON patch outside Secret paths. Treat the journal as sensitive.

The journal has the API requests only. What a workload does after a request created it is not in it.

## PII rules

Under a PII output rule ([output filters](gateway.md#output-filters)) the output of `exec` and `attach` passes the filter, `cp` and `port-forward` are refused, and the gateway asks the cluster for JSON and masks each answer:

| Answer | Under the rule |
| --- | --- |
| JSON | Read whole, then masked. The answers a session holds at one time share 64 MiB. |
| A watch | Line by line. A line over 1 MiB ends the watch. |
| Pod logs, and node logs through `containerLogs` and `logs` | As text, as they come. `\u` escapes of JSON appear as their characters. A NUL byte ends the log. A `containerLogs` answer sent as HTML or XML is refused. |
| Other text: `/metrics`, a listing of node logs or an HTML or XML file among them, a page behind a `proxy` path | Read whole, then masked as text. |
| Protobuf, YAML, images and every other type | `502 werbot: response format <type> cannot be masked`. |

The kubelet sends pod logs as `text/plain`, a node log file as `text/plain; charset=utf-8` and a listing as `text/html; charset=utf-8`.

Not found: a value escaped twice (JSON inside a JSON string) or encoded in another way, and in text that is no log a value with `\u` escapes behind other text. Response headers are not filtered. One of them is `Warning`, which `kubectl` prints and whose text can come from an admission webhook. A filter that fails ends the session.

The organization setting [`mask_output`](policies.md#output-masking) is separate: with `all` it masks the output of `exec` without `-t`, not of `logs`, API answers or copies.
