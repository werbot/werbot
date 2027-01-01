# SFTP and SCP

The gateway serves the SSH `sftp` subsystem on `ssh` resources. It does not pass the file transfer through blindly: it reads each SFTP request, resolves its paths at the target and decides it with the same command rules, folder rules and custom Cedar as a command ([policies.md](policies.md)). A refused request never reaches the target. The session is recorded as a query log of file operations, never as file content.

## Connect

```sh
sftp <login>+<resource>@<gateway-host>
scp ./app.tar.gz <login>+<resource>@<gateway-host>:releases/
```

- Add `-P <port>` when the gateway's SSH address is not on port 22. The resource page lists both hints for `ssh` resources.
- `scp` of OpenSSH 9.0 and later uses SFTP. `scp -O` (the legacy protocol) runs `scp -t …` or `scp -f …` as an exec instead, checked as a command with the path on the target side ([policies.md](policies.md#where-paths-come-from)). `rsync` is an exec as well.
- The target must serve the `sftp` subsystem for the login (OpenSSH: `Subsystem sftp`). Otherwise the client reads `sftp subsystem is not available on the target`.
- Only `ssh` resources serve SFTP. On another type the client reads `Resource <resource> does not support sftp sessions`. Without `+<resource>` it reads `Use ssh <login>+<resource>@<host> to run commands or forward ports`. The gateway refuses every other subsystem name.

The gateway writes its texts to stderr: stdout carries the protocol. OpenSSH `sftp` and `scp` print that stderr; the session ends with exit status 1.

## Access

A binding or a grant on an `ssh` resource allows the action `ssh.sftp` as it allows `ssh.exec`. The session opens as an exec of the reserved command `internal:sftp` decided on `ssh.sftp`:

- Locks, schedules, network and country rules, MFA rules and JIT grants apply as to an exec. An MFA prompt goes to stderr.
- The session list shows the command `internal:sftp`. An approval asked when the session opens (a custom policy on `ssh.sftp` that does not look at `sftp_op`) shows the approvers the command `internal:sftp`.
- An exec of the literal command `internal:sftp` (`ssh <login>+<resource>@<gateway-host> internal:sftp`) is refused on every entry point (`Access denied` over SSH).

Then each request is decided on its own, as the action `ssh.sftp` with the context below. The gateway decides from the policy snapshot it holds; the server is asked only for approvals.

## Operations

Each checked request has an SFTP operation name (`sftp_op`), risk classes and the paths it touches, each with an access:

| `sftp_op` | Classes | Paths |
| --- | --- | --- |
| `open` | `read` with the read flag or no write flag; `write` with `WRITE`, `APPEND`, `CREAT`, `TRUNC` or a flag version 3 does not define | The file, followed, with the same access as the class |
| `opendir`, `stat`, `statvfs@openssh.com` | `read` | The path, followed |
| `lstat`, `readlink` | `read` | The entry itself |
| `setstat` | `write` | The path, followed, `write` |
| `lsetstat@openssh.com`, `mkdir` | `write` | The entry, `write` |
| `remove`, `rmdir` | `destructive` | The entry, `write` |
| `rename`, `posix-rename@openssh.com` | `write` | Old and new entry, both `write` |
| `hardlink@openssh.com` | `write` | Existing path (followed) and new entry, both `write` |
| `symlink` | `write` | The link (entry, `write`) and its target (followed, `read`; a relative target from the link's folder) |
| `fsetstat`, `fsync@openssh.com` | `write` | The path of the handle, `write` |
| `fstatvfs@openssh.com` | `read` | The path of the handle |
| `copy-data` | `read`, `write` | Source handle `read`, destination handle `write` |
| `realpath`, `expand-path@openssh.com`, `home-directory`, `limits@openssh.com`, `users-groups-by-id@openssh.com` | `read` | None |
| Any other extension | `opaque` | None; outside every `only` folder rule |

- `read`, `write`, `readdir`, `fstat` and `close` are not decided on their own: they use a handle that an allowed `open` or `opendir` returned. After a policy change, the next request on an open handle decides its `open` or `opendir` again on the same paths. A deny refuses that request and every later one on the handle with the rule's message, and logs the `open` as `deny`; `close` still closes the handle at the target, and the `open`'s close line carries the rule's message as its error. A rule that asks for an approval does not stop an open handle, as it does not stop a running command. A decided operation on a handle the gateway does not know gets `invalid handle`.
- An unknown extension keeps its name in `sftp_op` when it is 1 to 64 printable ASCII characters without spaces and not the name of a request type (such as `remove`), else `extended`. A command rule on `opaque` (the preset `opaque` → `approval`, or a `deny`) covers it.
- `setstat` that sets the setuid or setgid bit is `write`, not `privilege`. Keep such changes away with host permissions.

The text of an operation (log, approvals, `context.command`) is `<sftp_op> <path>`, with a second path after ` -> `: `rename /srv/app/a -> /srv/app/b`, `symlink <link> -> <target>`, `copy-data <source> -> <destination>`. A path that holds ` -> ` or ` [= `, or starts with `"`, is quoted. A path given with a final `/` that the target follows to another place is shown as `<entry>/ [= <resolved path>]`, and both paths are decided.

## Paths

The gateway decides on the path the target resolves, never on the text the client sent:

- A followed path is the target's `REALPATH` of it; for a missing file, the parent's `REALPATH` plus the name. An entry is the parent's `REALPATH` plus the last name, so a final symlink is checked as the link itself. `.`, `..`, `//` and symlinks in folders resolve as the target resolves them.
- `~` in a folder rule is the login's home: the folder `sftp-server` starts in, read once with `REALPATH "."` when the session starts. So `~/app/**` and its absolute spelling (`/home/deploy/app/**`) match the same paths, unlike in an exec ([policies.md](policies.md#the-home-directory)). Under `ChrootDirectory` the paths are those inside the chroot.
- A path the gateway cannot resolve, an entry whose last name is `.` or `..`, or a link the target cannot follow is refused with `path cannot be resolved`. A missing parent folder gets `No such file` from the gateway; nothing is decided or logged.
- Each decided request costs one to four extra `REALPATH` or `LSTAT` round trips to the target per path (none for handle operations and operations without paths) plus one policy decision on the gateway. A request on a handle costs one decision only after a policy change. Their replies never reach the client.
- `realpath`, `expand-path@openssh.com` and `home-directory` are not checked against folder rules. A user can learn whether a path outside the allowed folders exists, but cannot list or read it.

Folder rules then work as for commands ([policies.md](policies.md#folders)): an `only` rule refuses a path of a matching access outside its globs, a `deny` rule a path inside them, and an `approval` rule asks first. The client reads `Permission denied`.

## Rules and custom Cedar

Command rules apply to each request by its classes: a `deny` rule on `destructive` refuses `remove` and `rmdir`, one on `write` refuses uploads, renames and new folders. A `deny` beats an `approval`. Custom Cedar policies see the action `ssh.sftp` and this context:

| Key | Value |
| --- | --- |
| `sftp_op` | The operation name of the table above; `""` on every request that is not an SFTP operation, including the session open. |
| `command` | The operation text. |
| `classes` | Its classes. |
| `paths` | The resolved absolute paths. |
| `path_hits`, `path_outside` | Folder rules hit, or not covering a path. |
| `kind` | `exec`. |

```cedar
@message("Production files are read-only")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource)
when { resource.hasTag("env") && resource.getTag("env") == "prod" && context.classes.containsAny(["write", "destructive"]) };

@message("No links")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource)
when { ["symlink", "hardlink@openssh.com"].contains(context.sftp_op) };
```

A refusal reaches the client as `SSH_FX_PERMISSION_DENIED` with the rule's `@message`, else `not allowed (<classes>)`, or `path outside allowed folders` for an `only` rule. OpenSSH `sftp` and `scp` print only `Permission denied`; the message is in the `error` of the query log line.

## Approvals

An operation under an `approval` rule waits, like a command ([policies.md](policies.md#command-approvals)). The approvers see its text with the resolved paths, for example `remove /home/deploy/app/old.log`. The client's stderr reads:

```text
Waiting for approval 0199f0c2-…, timeout 5m
https://werbot.example.com/activity/requests?id=0199f0c2-…
```

- Approved: stderr reads `Approved`, the gateway decides the operation again on its current policy and evaluates its paths again. When they now hit other folder rules, the operation is refused with `path rules changed during the approval; retry`.
- Denied, timed out, past the [limit of requests](mfa.md#rate-limits), or the server unreachable: the operation is refused with `approval denied`, `approval timed out`, `too many approval requests, try again in a minute` or `approval unavailable, try again later`; the session goes on.
- The gateway decides requests one at a time, in order, so a wait stops every later request of the session. One approval covers one operation: a batch upload under an approval rule asks once per file. For bulk work, use a folder rule or a JIT grant ([jit.md](jit.md)).

## Query log

An SFTP session is recorded as a query log (`recording.format` `querylog`), not as a terminal recording, whatever the resource records otherwise. File content is never written, and output masking does not apply. Replay, integrity check and the web UI table work as for databases ([databases.md](databases.md#query-log)); the table shows the operation, paths, bytes, the first 12 digits of `sha256` (the whole value in its tooltip and copy button) and the decision.

```json
{"t":0.041,"kind":"file","decision":"allow","classes":["write"],"bytes":5242880,"duration_us":210345,"sha256":"9f86d081884c7d65…","command":"open /home/deploy/releases/app.tar.gz","policy_ids":["binding:0199f0c2-…"]}
{"t":0.262,"kind":"file","decision":"deny","classes":["destructive"],"duration_us":1890,"command":"remove /home/deploy/releases/old.tar.gz","error":"no deletes","policy_ids":["command:0199f0c3-…"]}
```

| Key | Meaning |
| --- | --- |
| `kind` | `file`. |
| `command` | The operation text. |
| `classes`, `decision`, `policy_ids` | The decision: `allow`, `deny` or `approval` (allowed after an approval). |
| `bytes` | Data bytes read or written through the handle of an `open`. |
| `duration_us` | Time until the target answered; for an `open`, until its `close`. |
| `error` | The target's error message, or the refusal message on a `deny` line; `handle not closed` for a handle still open when the session ended. |
| `sha256` | SHA-256 of a whole transfer, hex. |

- A line is written when the target answers. An `open` is written at its `close`, with the bytes and `sha256`. A refused request is written at once, with `decision` `deny`; a request the gateway refused on its own (`path cannot be resolved`, `too many open handles`, an unknown handle) shows the client's raw paths quoted, or none when a path holds characters the gateway refuses.
- `sha256` is only there for a complete transfer: a download read in order from offset 0 up to the end of the file, or an upload written in order from offset 0 into a file opened with `TRUNC` (or `CREAT` with `EXCL`). A resumed, partial or out-of-order transfer, an empty one, a file read and written through one handle, or a file that another operation of this session changed while the handle was open (a second write handle, `rename`, `setstat`, `copy-data`) has none. Changes by other sessions or processes on the host are not seen.
- `session.queries` counts the lines.

## Agents

The baseline policy `agent:baseline:sftp` forbids `ssh.sftp` to every agent. It is a `forbid`, so no command rule or custom `permit` lifts it: agents never transfer files over SFTP ([agents.md](agents.md#baseline)).

## Limits

- SFTP version 3 (`draft-ietf-secsh-filexfer-02`) with the OpenSSH extensions above. Another version ends the session with `sftp: unsupported protocol version <n>`.
- A packet holds at most 256 KiB, a session at most 1024 open handles. A larger packet ends the session (`sftp: packet too large`); one more `open` gets `too many open handles`. With 65 requests in flight the gateway reads no more from the client until the target answers one: a client that sends more at once (`-R` over 64, paramiko) is slowed down, not refused. A target that advertises larger limits (`limits@openssh.com`) lets a client send packets the gateway refuses, and the session ends.
- Requests that wait at this limit stay in the memory of the gateway, less than 10 MiB for a session of an ordinary client, and count into the window limit of the gateway ([scaling.md](scaling.md#resources)). With the default of 192 MiB, about 20 large paramiko downloads of one person at once can reach it, and the gateway then closes some of them.
- The target must answer `STATUS` with a message and a language tag, as the protocol requires and OpenSSH does. Any other reply that breaks the protocol ends the session with `sftp: malformed packet`.
- A path with NUL or another control character, a bidirectional control, U+2028 or U+2029, invalid UTF-8, or over 4096 bytes is refused with `path cannot be resolved`, both from the client and from the target.
- A home that cannot be resolved ends the session with `sftp: cannot resolve home directory`. A home that is not an absolute clean path, or holds a control character or one of `*?[\`, ends it with `sftp: unsupported home directory`.
- Requests are decided in order, and the gateway expects the target to serve them in order, as OpenSSH does.
- The check and the operation are two steps. Another process on the host can swap a symlink between the gateway's `REALPATH` and the operation; Werbot cannot close that window. The boundary is the account's permissions and `ChrootDirectory` ([ssh-hardening.md](ssh-hardening.md#accounts-for-files-only)).
- Folder rules compare path strings. On a case-insensitive file system (APFS, NTFS) a rule on `secret` does not match `SECRET`, and a hardlink is judged by the path the client used.
- A session that ends cleanly exits with status 0: the target's own exit status is not passed on. A session the gateway refuses, or ends on an error, exits with status 1. A session the gateway closes (access revoked, Terminate, a lock, shutdown) ends without an exit status.
- A gateway older than the server serves no SFTP ([upgrading.md](upgrading.md#sftp-and-scp)).
