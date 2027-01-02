# Failure modes

What happens to running and new sessions and to data when a part of Werbot fails.

## Failure matrix

Tests that prove the phase 2 rows: [parity table](maintainers/parity.md#failure-matrix); the phase 3 rows: [phase 3 failure matrix](maintainers/parity.md#phase-3-failure-matrix).

| Failure | Active sessions | New sessions | Data |
| --- | --- | --- | --- |
| `One server replica` | Live. | Served by the other replicas; the gateway reconnects within 5 s. | No loss. |
| `One server replica that carries relayed SSH connections` ([gateway.md](gateway.md#relay)) | The relayed connections it carries end. Every other session is not affected. | The client connects again, and another replica takes it. | No loss. |
| `All server replicas or PostgreSQL` | Live; relayed connections ([gateway.md](gateway.md#relay)) end when their server replica stops. | Refused with `Gateway is not ready, try again later` (fail-closed: credentials are not cached on the gateway). | Recording chunks, `FinishRecording` and `EndSession` wait in the gateway spool. |
| `Primary of PostgreSQL is replaced by a standby` ([scaling.md](scaling.md#postgresql)) | Live. A binding removed, an access revoked, a lock or a rule set on the new primary reaches the gateways at most about 30 s after it accepts writes, and ends the sessions that it forbids. | Refused as in the row above until the new primary accepts writes. When the old one vanished without closing its connections, the gateways decide with the last policy they have until the change arrives, at most about 30 s, and a web terminal does not open in that time. A member who was removed or disabled is refused at once. | As in the row above. With asynchronous replication the new primary may lack the last changes: check removed accesses and locks made just before the failure ([data keys](organization-data.md#backup)). |
| `Database roles missing or wrong` when a server starts ([database-roles.md](database-roles.md#roles)) | Not affected by the server that does not start. While no other replica runs, as in the row above. | The server does not start: `database roles missing: run "werbot-server migrate --print-roles-sql"`, with the reason. While no other replica runs, as in the row above. | No migration runs and nothing changes. When roles or grants are missing, run [the SQL](database-roles.md#without-createrole), which `werbot-server migrate` prints too before it exits with code 2. Otherwise change what the reason names. Then start the server again. |
| `Gateway instance` | Break (TCP); the client reconnects through the balancer. | Served by the other instances of the pool. | The server closes the sessions with `gateway_lost` within 2.5 minutes and lists them as [sessions that may still run](#a-gateway-without-a-link-to-the-server); the recording tail uploads after a restart when the disk is persistent. |
| `S3-compatible storage` | Live. | Work. | `IngestChunk` answers `Unavailable`, chunks go to the spool and upload later. |
| `Own recording bucket of an organization does not answer, refuses or is slow` ([organization-data.md](organization-data.md#own-recording-bucket)) | Live; a session with more than 64 MiB unsent ends with `recording_unavailable`. | Work. A gateway whose recording spool reaches its cap refuses new recorded sessions ([configuration.md](configuration.md#readiness-drain-and-limits)). | `IngestChunk` and `FinishRecording` answer `ResourceExhausted`: the chunks and the end of these recordings wait in the gateway spool and upload later, and the gateway goes on with the other recordings of the organization. When such an upload takes long to fail, the others wait for it, up to 5 s at a time. A running recording whose bucket was changed or removed waits in the same way until the old settings return. An upload has 5 s, with the time to read the settings and the secret of the bucket. Each server runs at most 4 uploads of the organization at once. Replay, verification and query logs of recordings in the bucket fail until it answers. Retention keeps the recordings that are due and logs `recording retention: recordings that are due stay` once per organization and pass. While the bucket is changed or removed, `recording.lock` tries again every hour. A gateway serves one organization, so recordings of other organizations are not delayed. |
| `Data key of an organization is missing or cannot be read` ([organization-data.md](organization-data.md#when-a-key-cannot-be-read)) | Live; a session with more than 64 MiB unsent ends with `recording_unavailable`. | Sessions that need a secret of the organization fail. Database, MCP and SFTP sessions, whose recording is opened at the start, are refused with `recording unavailable`, also when they need no secret. A gateway whose recording spool reaches its cap refuses new recorded sessions. | `IngestChunk` answers `ResourceExhausted`, so the chunks of encrypted recordings wait in the gateway spool until the key is back, and the gateway goes on with recordings that do not need it. While PostgreSQL does not give the key, the answer is `Unavailable` and all uploads of the gateway wait. Replay and verification of encrypted recordings answer `the encryption key of the organization cannot be read; ask the operator`, without reporting tampering, and change nothing. Secrets of the organization cannot be opened, the secret of its own recording bucket among them. When a new key was made in place of the lost one, new recordings use it. A recording that began with the lost key is never continued with the new one: its chunks wait, and replay, verification and its query log name the key, until the lost key is restored. Retention keeps the recordings that are due and logs `recording retention: recordings that are due stay` once per organization and pass. Other organizations are not affected by a missing key. |
| `SMTP, firehol and GeoIP feeds` | Not affected. | Not affected. | River retries; the old data stays. |
| `A session gate does not decide` | Not affected. | Refused with `session gate timed out` 20 s after the start; the session ends with `gate_denied`. | No loss. |
| `No moderator joins` | Not affected. | A moderated session waits for the moderation rule's join timeout (5 minutes by default, 1 minute to 1 hour per rule); then it is refused with `moderation timed out: no moderator joined` and ends with `gate_denied`. | No loss. |
| `Panic in a connector or front` | Only that session ends. | Work. | `end_reason` is `internal_error`, the stack goes to the log, `werbot_gateway_panics_total` grows. |
| `Overloaded instance` | Live. | Refused with `Gateway is busy, try again later` at `WERBOT_GATEWAY_MAX_SESSIONS`; `/readyz` answers 503. | No loss. |
| `One user at WERBOT_GATEWAY_MAX_SESSIONS_PER_USER` | Live. | Those of this user are refused with `You have too many open sessions on this gateway, close some and try again`; those of others work and `/readyz` stays 200. | No loss. |
| `Total spool ≥ WERBOT_GATEWAY_SPOOL_MAX` | Live; a session with more than about 1 MiB unsent waits for the upload ([long transfers](gateway.md#long-transfers)). While the server does not answer, one that reaches 64 MiB ends with `recording_unavailable`. | Recorded sessions (`ssh` terminal and exec, `telnet`) are refused with `Gateway is busy, try again later`; `ssh -L`, `tcp` and `udp` are not recorded and keep working. | No loss. |
| `Database unreachable (postgres, mysql, redis, mongodb or elasticsearch resource)` | The session ends with `error` (on `elasticsearch` the request fails and the session goes on). | A client gets `08006 werbot: connection to <resource> failed` (ERR 1105 with the same text on `mysql`, `-ERR` on `redis`, error 6 `HostUnreachable` on `mongodb`, HTTP 502 on `elasticsearch`); resource health becomes `unhealthy`. | No loss. |
| `Query log buffer full (slow recording upload)` | Live; the session slows down until the log catches up, and so do statements over 512 bytes in other sessions of the same person. | Work. | No loss: lines are never dropped; `werbot_gateway_querylog_blocked_total` grows. |
| `SQL parser panics, traps or is not warmed up (postgres resource)` | Live; the affected queries are `opaque`: agents are refused, people get `opaque` under their query rules, people without query rules are not affected. After a trap the parser stays broken until the gateway restarts (`werbot_gateway_sql_parser_broken{type}` is 1, [databases.md](databases.md#limits-of-the-classifier)). | Same. | No loss. |
| `Session lexes texts unlike the classifier (mysql resource: sql_mode with NO_BACKSLASH_ESCAPES or ANSI_QUOTES, a GBK-family character set)` | Live; every operation is `opaque`: agents are refused, people get `opaque` under their query rules, people without query rules are not affected. | Same. With `allowed_databases` text commands are refused (`werbot: database check unavailable: unsupported sql_mode or character set`) ([databases.md](databases.md#limits-of-the-mysql-classifier)). | No loss. |
| `agent_readonly credential fails its check` (`has_write` or `error`) | Agent sessions on the database end with the next policy snapshot. | Agents are refused and do not see the database; people are not affected ([databases.md](databases.md#agent-credential)). | No loss. |
| `Client sends no startup packet (postgres resource)` | Not applicable. | The connection closes after 10 s with no session row. | No loss. |
| `Server unreachable (ssh resource with the ssh_ca credential)` | Live. | The gateway gets no certificate for the session key (fail-closed, one tunnel call with a 10 s deadline), so the connection to the target does not open; `password` and `private_key` resources follow the server row above ([ssh-ca.md](ssh-ca.md#the-ssh_ca-credential)). | No loss. |
| `Key store unavailable` (Enterprise: the KMS or HSM holding a CA or OAuth key fails or times out after 5 s, its kind is not registered or `kms` is not enforced) | Live; certificates and tokens issued earlier still verify without the store. | Everything that needs a signature of that key is refused with `key store unavailable` (Unavailable): `ssh_ca` sessions of a target CA in the store (the gateway gets no certificate), `werbot` user certificates, host enrollments and renewals, workload JWTs and MCP assertions; `/oauth/token` answers `server_error`. No built-in key signs instead ([ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store)). | No loss; `werbot_key_store_sign_errors_total{kind}` grows. |
| `Host certificate renewal fails` (`werbot host renew`: server unreachable, timer stopped) | Not affected. | Work until the certificate expires: it is valid for 30 days, the timer retries daily, every owner and admin gets one email 7 days before the end, and `werbot host status` exits 1 from then on. After expiry resources with `host_cert_required` refuse the host with `SSH host key mismatch for <resource>` ([ssh-ca.md](ssh-ca.md#renewal)). | No loss. |
| `Host revoked` (Hosts, Revoke) | Not affected. | Resources with `host_cert_required` refuse the host at once: its serial reaches every gateway within seconds. No expiry email is sent for a revoked host ([ssh-ca.md](ssh-ca.md#revocation)). | No loss. |
| `Target unreachable` | The channel closes, `end_reason` is `error`. | Resource health becomes `unhealthy`. | No loss. |
| `Secret store unreachable (Vault, OpenBao, a cloud store, CyberArk or Delinea)` | Live: the gateway read their credential when they opened. An approved agent write needs the write credential again and is refused. | Sessions on resources whose credential is a reference to that store are refused with `credential store unavailable` and end with `error`; resources with stored credentials work. Resource health becomes `unhealthy` with the same text ([vault.md](vault.md#refusals)). | No loss. |
| `Store kind not in the gateway binary, or its license feature not granted` | Live. | Sessions on references to stores of that kind are refused with `credential store unavailable` without a store request; an expired license keeps references working ([connectors.md](connectors.md#secret-store-references)). | No loss. |
| `Server unreachable (web application, site resource)` | Requests go on for up to 30 s after the last successful check of the app session. The gateway tries a new check from 15 s on, at most once a second for each session; until 30 s a failed one changes nothing. An internal error of the server, for example without its database, counts as an outage too and does not end the session. After 30 s requests get `503 werbot: gateway is not ready, try again later` until the server is back (fail-closed), and the session stays. | A login or a new app session is refused with the same `503`; the UI cannot start an application ([apps.md](apps.md#failures)). | No loss. |
| `Apps domain certificate expired or not loaded` (site resource) | Live until the browser refuses the expired certificate. | Browsers refuse the connection; with no certificate the front accepts no handshake. The gateway keeps the last certificate that loaded and logs one line for each change; the UI warns 30 days before the expiry. Replace it under Gateways ([apps.md](apps.md#apps-domain)). | No loss. |
| `Server unreachable while a site request needs an approval` | Live: other requests go on from the snapshot for up to 30 s (the row above). This request gets `503 werbot: approval unavailable, try again later` and is not sent ([apps-presets.md](apps-presets.md#approvals)). | Refused with `503`. | No loss. |
| `Request budget of a cloud preset used up` (site resource) | The request gets `429 werbot: request budget exceeded` with `Retry-After` and is not sent; the session goes on. The budget is kept per gateway instance and is full again after a restart, so the cloud can still answer its own `429` ([apps-presets.md](apps-presets.md#request-budget)). | Open; they share the budget of the resource. | No loss. |
| `Body over 1 MiB on a site request that needs an approval or a check of the body` | The request gets `413 werbot: request body too large for policy check (1 MiB)` and is not sent. Other bodies stream without this limit. | Not affected. | No loss. |
| `Answer of a web application cannot be masked or filtered` (site resource, an agent's session or one under a PII rule) | The request gets `502` with the reason, and nothing of the answer is shown; the session goes on. The application has already handled the request, a write included. Under a PII rule WebSocket and gRPC requests get `403 werbot: output filter does not support websocket or grpc` and are not sent ([gateway.md](gateway.md#output-filters)). | Not affected. | No loss. |
| `Upstream of a web application drops` (site resource) | The request fails with `502 werbot: upstream unavailable`; the cause is not shown; the application may have carried it out; the app session goes on. | Work once the upstream is back. | No loss. A WebSocket closes. |
| `MCP upstream unreachable (mcp resource)` | The session goes on; a tool call is the tool error `werbot: upstream unavailable: <cause>`, another request gets 502 ([mcp-proxy.md](mcp-proxy.md#protections)). | Open (the session start does not reach the upstream) and fail the same way; resource health becomes `unhealthy` (the check posts `server/discover`). | No loss. |
| `Client metadata document (CIMD) unreachable` (an MCP client's document at its `client_id` URL, or `<WERBOT_PUBLIC_URL>/oauth/mcp-client` for an `oauth` mcp resource) | Not affected. | Remote MCP: once no valid copy is cached (5 minutes to 24 hours), the client's login fails on the authorization page with `400 invalid client_id or redirect_uri`; clients already logged in keep their tokens and refresh them ([mcp-remote.md](mcp-remote.md#client-metadata-fetch)). MCP proxy: a member's **Connect** is refused by the authorization server, which cannot read the document to verify the redirect URI and shows its own error page. Members already connected keep their stored tokens. | No loss. |
| `Server unreachable during a database session` (`postgres`, `mysql`, `redis`, `mongodb` or `elasticsearch` resource) | Live: the gateway decides every operation from the policy snapshot it holds and calls the server for none. An operation that needs an approval is refused with `approval unavailable, try again later`, and an approved agent write is refused because it needs the write credential from the server. | Refused with `Gateway is not ready, try again later` (fail-closed: credentials are not cached on the gateway). | Recording chunks of the query log wait in the gateway spool. |
| `Server unreachable during an mcp session` | Live: tools pinned `approved` keep working (the pins are in the snapshot); a tool the session sees for the first time stays hidden (its report fails); a credential refresh after a `401` fails and the call is a tool error. | Refused with `Gateway is not ready, try again later`. | No loss. |
| `Server unreachable during an SFTP session` | Live: each operation is decided from the snapshot the gateway holds; an operation that needs an approval is refused with `approval unavailable, try again later` ([sftp.md](sftp.md#approvals)). | The `sftp` subsystem does not open: the client reads `Gateway is not ready, try again later` on stderr. | Recording chunks of the query log wait in the gateway spool. |
| `Access revoked` | Sessions without access close with `access_revoked` after the next snapshot, within 1 s (60 s for schedules); a revoked grant or a new lock usually within 2 s, an expired grant within 1 s of `expires_at` ([jit.md](jit.md#ending-sessions)). | Refused with `Access denied`; event `session.deny`. | No loss. |
| `Server unavailable while a request waits for approval` | Live. | `werbot request` fails at its next poll (every 5 s) with the connection error; the request stays `pending` on the server and expires after `request_pending_ttl` (a timeout is always a denial). | No loss: the request, the decision and the grant are in PostgreSQL. |
| `Source of organization plans down or hanging` ([plans](#plans-of-organizations)) | Live. | Served by the last known plan, or by the license where none is known, after a wait of up to 2 s where the plan is not cached. | No loss: nothing is deleted because of a plan. |
| `Plan limit reached` ([usage.md](usage.md#limits)) | Live: a limit never ends existing access. | Sessions of existing members and agents work. A new relayed connection is refused with `429`, and the creation of a member, agent or pool with `plan limit reached: <limit>`. | No loss. |
| `A function leaves an organization's plan` ([plans](#a-function-leaves-a-plan-and-comes-back)) | A person's session keeps the gates and filters it opened with; an agent's stream session ends with `access_revoked` when the module rules change. | They open without the protections of that function, or are refused where the function is needed to open them. | Settings are kept. |
| `Module approval rule unavailable` (the module that set a policy's `rule` is not loaded or its license feature is not granted) | Not affected. | A new request under that policy is refused with `approval rule unavailable` and nothing is stored; an approve of a pending request under the rule is refused the same way, while an owner or admin can still deny it and it still expires (fail-closed, never decided by the core rule; [jit.md](jit.md#votes-and-approval-rules)). An owner or admin resets the policy to the core rule on **Policies**, **Approval policies**. | No loss: votes, the rule and its snapshot stay in PostgreSQL. |
| `PagerDuty unavailable` (Enterprise on-call: timeout, error answer, rejected token) | Not affected. | The request stays manual: the on-call hook adds no vote and never fails the request, so approvers decide it as usual. A failed answer is never cached; the next request asks PagerDuty again. | No loss. |
| `Policy context provider unavailable` (Enterprise: a module that adds approval attributes such as `risk` fails, panics or takes longer than 2 s) | Not affected. | Its attributes are left out, so an auto-approval condition that reads them is false and the access request waits for a vote ([jit.md](jit.md#auto-approval-conditions)); `werbot_policy_context_errors_total{provider}` grows. | No loss. |
| `Slack, Teams or Telegram unavailable` (Enterprise chat approvals) | Not affected. | Not affected: approvers decide on **Requests**, where the link of each chat message leads ([jit.md](jit.md#chat-approvals)). Undelivered chat messages are `notify.channel` jobs that River retries. | No loss: requests and votes are in PostgreSQL. |
| `Jira or ServiceNow unavailable` (Enterprise ITSM: timeout, error answer, rejected credentials) | Not affected: an outage never revokes a grant; the ticket check of live grants (every 5 minutes) tries again. | A request under a policy with `require_ticket`, break-glass included, is refused with `ticket system unavailable` and nothing is stored (fail-closed); requests under other policies are not affected. Ticket votes and tickets Werbot opens for requests wait for the next sync (every 30 seconds) ([jit.md](jit.md#request-ticket)). | No loss: requests, votes and ticket links are in PostgreSQL. |
| `Server unavailable while a command waits for approval` | Live. | The command keeps waiting: the gateway reads the approval status every 15 s and logs failed reads. A decision made meanwhile runs or refuses the command at the next successful read; with no successful read by the deadline (`command_approval_ttl`) the user gets `Approval timed out`. A command that needs an approval while the server is unreachable is refused with `Gateway is not ready, try again later` (`RequestApproval` fails). | No loss: the request and the decision are in PostgreSQL. |
| `Target cannot run pwd -P when a command console starts` | Not affected. | The console session closes with `Console unavailable: cannot read working directory` ([policies.md](policies.md#command-console)). | No loss. |
| `Server unavailable while a console line waits for approval` | Live; the console stays open. | The line waits as an exec command does (see the row above): with no successful status read by the deadline it gets `Approval timed out` and the console shows the next prompt. | No loss: the request and the decision are in PostgreSQL. |
| `NOTIFY lost while a replica reconnects LISTEN` | Live. | A waiting command learns a decision made meanwhile at its next status read, within 15 s. After a tunnel reconnect the server also resends the decisions of the last 10 minutes of that instance. | No loss. |
| `Server replica dies that carries a web terminal or live view` (the replica of the browser connection or the one holding the gateway tunnel) | SSH sessions are not affected. The web session ends with `error`. A browser whose own replica survives closes with `1011` within about 10 s (a bridge ping after 5 s without frames + 5 s timeout). The gateway notices a dead tunnel replica only through its tunnel ping (15 s + 10 s), so the target session can outlive the connection by up to 25 s. | The user presses Reconnect and gets a new session through another replica. | No loss. |
| `Internal listener unreachable (WERBOT_INTERNAL_URL wrong, firewall, replica down)` | Not affected. | A web terminal or live view that needs a bridge through it closes with `1011`; one served by the replica that holds the tunnel works. | No loss. |
| `NOTIFY lost (terminate, stream open)` | Live. | A terminate is sent again when the gateway tunnel connects and after a replica reconnects `LISTEN`, so it takes effect, later than 2 s. The sessions of a disabled member also end with the next policy snapshot (`member:disabled`, `access_revoked`; [sso.md](sso.md#disabling-a-member)). A lost stream-open signal is not sent again: the browser gets `1011` after the 10 s wait for the gateway and the user retries. | No loss. |
| `Gateway without a tunnel, lock_mode = best_effort` | Live on the last snapshot; revokes and locks wait for the reconnect. A grant still ends on time: the gateway timer works from the last snapshot. So does a [support access](support-access.md#limits). | Refused with `Gateway is not ready, try again later`. | No loss. |
| `Gateway without a tunnel, lock_mode = strict` | End with `policy_stale` once the tunnel has been down for more than 60 s (checked every 5 s: 60 to 65 s after the gateway notices the loss, which is at once for a closed connection and within 25 s for a silent line); a reconnect before that resets the wait. Grant expiry works as in `best_effort`. | Refused with `Gateway is not ready, try again later`. | Session ends wait in the spool. |
| `The installation waits for its confirmation` (the server found another database or address at its start, or runs with `WERBOT_OUTBOUND=off`; [below](#a-restored-backup-and-a-copy-of-the-database)) | On gateways on other hosts they end with `policy_stale` 60 to 65 s after the gateway lost its connection, or, when the server was away for longer, within about 40 s after its start, with both lock modes; the others ended with the restart of the server. Revokes and locks wait for the confirmation. | Refused with `Werbot is waiting for its operator to confirm this installation, contact your administrator`. | Mail, jobs and deletions wait in the queue, session ends and recordings in the spool of the gateway. After more than 8 hours a gateway may have to be [connected again](#connect-a-gateway-again), and what waits in its spool is then lost for the server. |
| `Gateway refused by the version policy` (older than N-2 after a server upgrade, [gateway.md](gateway.md#versions)) | As without a tunnel: they go on, and `strict` ends them after 60 s. The server marks them ended with `gateway_lost` within about 2.5 minutes and lists them as [sessions that may still run](#a-gateway-without-a-link-to-the-server). | Refused with `Gateway is not ready, try again later`; the gateway retries after 1 s at first, later about every 30 s. | No loss: recording chunks and session ends still arrive, because those calls check the certificate and not the version. Upgrade the gateway, or set `gateway_min_version`. |
| `Authorization server unavailable` (the CLI cannot reach the server) | Live. | `werbot login`, the commands that call the API (`ls`, `ssh`, `status`) and certificate renewal fail. OpenSSH through `werbot ssh-config` fails at every new connection too, because `werbot proxy` asks the server for your resources first ([cli.md](cli.md#openssh-config)). | No loss. |
| `Server unavailable while an application signs people in with Werbot` ([idp.md](idp.md)) | The application keeps its own session, and tokens it already has are valid until they expire (at most 5 minutes). Its requests go through the gateway, which answers `503` once the last successful check of the session is 30 seconds old ([apps.md](apps.md#failures)). | The sign-in fails (fail-closed): the application cannot reach `/oauth/authorize` or `/oauth/token`. Start it again when the server is back. | No loss. |
| `Access ended while a person is signed in to an application with Werbot` (binding removed, lock, member disabled) | The gateway refuses the person's requests ([apps.md](apps.md#sign-in)). The application's own session goes on until the application ends it, and works for a client that reaches the application past the gateway ([idp.md](idp.md#what-a-sign-in-does-not-do)). | Refused with `access_denied`; a disabled member cannot sign in to Werbot at all. | No loss. |
| `Server unavailable while a person opens a cloud console` ([idp-consoles.md](idp-consoles.md)) | An open console goes on: no gateway and no server take part in it. | Fails (fail-closed): nothing signs a sign-in without the server, also when it starts in the cloud. Open the console again when the server is back. | No loss. |
| `Access ended while a cloud console is open` (binding removed, lock, member disabled) | The console stays open until the cloud ends its session. Werbot cannot end it ([idp-consoles.md](idp-consoles.md#what-werbot-cannot-end)). | Refused: the console looks as if it did not exist; a disabled member cannot sign in to Werbot at all. | No loss. The cloud keeps its own audit log of what was done. |
| `Identity provider unavailable` (OIDC, SAML IdP or LDAP/AD directory; [sso.md](sso.md#idp-unavailable)) | Live. The `idp.recheck` job treats an unreachable IdP or directory, and any error of its check, as no answer, so sessions are not revoked. | A login through it fails: a redirect login returns to the login page with `Sign-in with the identity provider failed.`, a form login answers `identity provider unavailable`; password login still works, in an organization that [requires SSO](sso.md#requiring-sso) only for owners. | No loss. |
| `DNS does not answer for a verified domain` ([sso.md](sso.md#verified-domains)) | Live. | Not affected for 7 days from the first daily check without an answer. After that the domain is no longer verified, and the next sign-in follows that. | No loss. The audit log gets `org_domain.unverify` with the reason `dns_unavailable`. When DNS answers again, verify the domain again. |
| `SSF transmitter unavailable` (Enterprise) | Live: nothing is revoked while no event arrives. | Not affected. SCIM and `idp.recheck` still disable members; poll streams fetch the missed events after the transmitter is back ([sso.md](sso.md#disabling-a-member)). | No loss. |
| `MFA confirmation did not arrive` (the user did not confirm, or the server is slow) | Live. | The gateway reads the challenge status every 2 s and waits 60 s; then the user reads `Permission denied (MFA timeout)` and the connection closes ([mfa.md](mfa.md#ssh)). A read that fails is logged and the wait goes on. | No loss: the challenge expires on the server. |
| `mfa_confirmed lost` (NOTIFY or stream message missed) | Live. | The confirmation is only a hint; the 2-second poll of the status finds it, so the login opens at most 2 s later. | No loss. |
| `rate_limit with the database down` | Live. | A login or an MFA attempt that must be counted is refused (fail-closed), never allowed; `POST /oauth/token` gives no token and asks for another try (next row). | No loss. |
| `PostgreSQL busy or unreachable while a sign-in is checked` | Live. | Nobody is let in, and no session, token or key is called invalid. API calls, `/api/` and `/v1/ssh/` answer 503 with `Retry-After`, a gateway answers `Gateway is not ready, try again later`. `POST /oauth/token` answers 503 `temporarily_unavailable` with `Retry-After`, or `slow_down` to a device login that polls. `werbot` keeps its login, tries a refresh three times and then says `the server is busy or cannot reach its database; you are still logged in, try again later`. | No loss. When PostgreSQL goes away in the moment in which it stores a new refresh token, and stays away, the CLI or MCP client has to log in again ([security.md](security.md#cli-sessions-and-user-certificates)). |
| `Client clock skew` | Not affected. | A certificate is valid from 1 minute before the server time. A larger skew fails renewal with `clock skew <d> between this computer and <server>; sync the system clock`. | No loss. |
| `WebSocket input behind an L7 balancer` (idle timeout, dropped connection) | The gateway pings every connection every 30 s, so the idle timeout of the balancer (nginx 60 s, Cloudflare 100 s, AWS ALB 60 s) does not close it ([gateway.md](gateway.md#websocket-input)). A dropped connection ends its sessions; `werbot connect` reconnects with backoff and prints `connection to the gateway lost; reconnecting`. | Work through the balancer. | No loss. |
| `werbot connect --vnet killed` (`kill -9`, crash) | Connections through the virtual addresses break. | Need a new `werbot connect --vnet`. Linux: the interface `werbot0`, its route and DNS settings go with the process. macOS: remove the resolver file yourself, `sudo rm /etc/resolver/<org>.werbot` ([vnet.md](vnet.md#cleanup)). | No loss. |
| `Lock hook fails` (Enterprise WORM: `recording.lock` cannot set the retention of a finished recording, for example S3 unreachable) | Not affected. | Not affected. | The recording is readable and verifiable but not locked yet; River retries `recording.lock` (`internal/session/lockjob.go:34`) with River's default policy (no `MaxAttempts`: 25 attempts, backoff `attempt^4` seconds, about 20 days), and its `retain_until` is set only when one succeeds. The audit log of the organization gets `recording.lock_delayed` at the 5th attempt and `recording.lock_given_up` at the last one, with the session and the code of the bucket. Until the job is over `recording.retention` does not delete the recording, so it can stay up to about 20 days longer than its retention. After the 25th failure the job is discarded: the server logs `jobexecutor.JobExecutor: Job errored` (without `; retrying`) with `job_kind` `recording.lock`, and the recording stays unlocked and follows the organization's recording retention. Recordings finished while `worm` is not enforced are never locked by rules. A recording that was never finished, because its gateway did not come back, has no such job: when it is due it is deleted without its rule being asked; legal holds are asked. |
| `Legal hold job cannot read a bucket, or the bucket refuses` (Enterprise WORM: `worm.hold_apply`, `worm.hold_release`) | Not affected. | Not affected. | Werbot keeps the held recordings; only the S3 legal hold on their objects is missing, or stays after a release. Recordings in other buckets are done first. The job waits 1, 4 and 16 minutes, then an hour each time, without end while the bucket was removed, does not answer or refuses without an S3 error code. A bucket that refuses with one (`AccessDenied`) is tried once a day after the first hour and given up after 25 attempts, about 20 days. While another bucket of the hold cannot be read, both are tried every hour: the 25 attempts are then over in less than a day, and the job goes on after them. The audit log of the organization gets `legal_hold.storage_unavailable` when the waits reach an hour, `legal_hold.storage_available` when none waits any more, and `legal_hold.given_up` after the 25th refusal. A bucket that refuses only to say whether an object has a legal hold (`s3:GetObjectLegalHold`) does not stop the job: the hold is set, and its release leaves the S3 legal hold on the object and names it ([Recording retention](https://docs.werbot.com/enterprise/worm/#when-a-bucket-cannot-be-read)). |
| `A request to turn an S3 legal hold off gets no answer` (Enterprise WORM: `worm.hold_again`) | Not affected. | Not affected. | The bucket can carry the request out later, also when a new hold has locked the object again by then. So an hour after a hold job finds such a request, `worm.hold_again` looks at those objects and sets their S3 legal hold again while an active hold covers the recording. It leaves a legal hold that somebody else set. A bucket that cannot be read or refuses makes the job fail: it is tried 25 times over about 20 days and discarded. Only the server log shows this (`Job errored` without `; retrying`), and the S3 legal hold can then be missing on those objects. Werbot keeps the recording all the same. To lock the objects again, create a second hold with the same users, resources, window and session IDs. |
| `Recordings bucket without Object Lock` (Enterprise WORM rule save) | Not affected. | Not affected. | The rule is not saved: `object lock is not enabled on the recordings bucket`, `recordings storage does not support object lock` (file system), `Cloudflare R2 does not support the S3 Object Lock API; use AWS S3 or SeaweedFS 3.94 or later` (no request is sent), or `the storage does not implement the S3 Object Lock API (SeaweedFS 3.94 or later is required)` (`internal/session/recstore/lock.go:24`). |
| `Server stops while recording.retention deletes a recording` | Not affected. | Not affected. | The rest of that recording goes with the next run. If a legal hold or a longer retention came meanwhile, the rest stays, and the recording is shown as incomplete ([audit-export.md](audit-export.md#retention)). |
| `Legal holds cannot be read` (Enterprise WORM hook error, or the table `ee_legal_hold`, also one that Enterprise left) | Not affected. | Not affected. | Nothing is deleted: `recording.retention` keeps the recording and counts it in `werbot_recording_retention_skipped_total{reason="failed"}`; `audit.retention` drops no month and fails, so River runs it again. A month whose holds can be read but not checked in time stays until the next daily run and is counted in `werbot_audit_retention_kept_total` ([scaling.md](scaling.md#metrics)). When it is the table, `recording.retention` fails too and is run again, and the error names the table. A deletion of an organization is refused, and a [purge waits](#a-purge-that-waits). |
| `Audit export sink unreachable or refusing` | Not affected. | Not affected. | Events wait in the queue and are retried up to every hour; none are lost unless retention deletes them undelivered, which writes `export.gap` (`WERBOT_AUDIT_RETENTION` drops whole months, the [retention of a plan](usage.md#retention-by-plan) deletes by the day); after 1 hour of failure owners and admins get an email and a banner ([audit-export.md](audit-export.md#failing-sinks)). |
| `SIEM unavailable` (a module sink kind: Splunk, Elastic, Sentinel, QRadar, Datadog) | Not affected. | Not affected. | As for any sink: events wait and are retried up to every hour, the cursor moves only after the SIEM accepted a batch, and after 1 hour of failure owners and admins get an email and a banner. A late event is still delivered, with the delivery time ([audit-export.md](audit-export.md#sink-kinds)). |
| `Module sink kind not licensed or no longer installed` | Not affected. | Not affected. | The sink fails with `feature not licensed` or `unknown sink kind` and keeps its cursor: export resumes from the same event when the license or the module is back. Events that retention deletes before that (`WERBOT_AUDIT_RETENTION` by whole months, a plan's retention by the day) are lost, with `export.gap`. Delete the sink otherwise ([audit-export.md](audit-export.md#sink-kinds)). |
| `Monthly audit table missing` (server down at a month change, failed `audit.partitions` job) | Not affected. | An audited change (a login, a session start) fails and rolls back instead of losing its audit event. | No loss. Server start and the daily `audit.partitions` job create the tables three months ahead ([audit-export.md](audit-export.md#retention)). |
| `Remote forward revoked` (`ssh -R`: access revoked, `remote_forwarding` turned off, idle timeout, maximum duration, Terminate) | The gateway stops listening on the target and closes the client's SSH connection, so `ssh -R` learns that the forward is gone. | A new `ssh -R` is checked against the current policy. | No loss. |
| `LLM unavailable` (endpoint down, timeout, error answer, masking failed) | Not affected. | Not affected. Explain answers `llm unavailable` and shows no explanation; approvals are decided as before ([llm.md](llm.md#explain)). | No loss: nothing is stored for the failed call. |
| `Enterprise license expired` (14 days after the expiry date) | Not affected. | Not affected: modules keep enforcing what is configured (protections, sign-in, exports); module settings are frozen with `license expired` until a new license is uploaded ([enterprise.md](enterprise.md#states)). Module audit sinks keep exporting; an admin may only disable or delete them ([audit-export.md](audit-export.md#sink-kinds)). Dynamic database users and password rotation keep working; an admin may only turn them off for a resource. Moderated sessions keep working; an admin may only delete moderation rules. | No loss. |
| `Gateway pool without a required Enterprise module` (instances mixing `werbot-server gateway` and `werbot-server-ee gateway`, or a module unavailable on an instance) | Not affected. | Sessions that require the module open only on instances that run it; elsewhere the user gets `Gateway pool is missing a required module, contact your administrator` and the session ends with `module_unavailable` (denial reason `module_unavailable` before the start). The pool is marked `degraded` ([gateway.md](gateway.md#enterprise-modules)). | No loss. |
| `Module snapshot part fails` (a module's data for the snapshot) | Live. | The rest of the snapshot still reaches the gateways; the module is unavailable on the pool's instances until a build succeeds, so sessions that require it are refused as in the row above ([gateway.md](gateway.md#enterprise-modules)). | No loss: the gateway keeps the module's previous part. |
| `Module does not finish its work on a snapshot` (the metric `werbot_gateway_module_updates_stuck` is 1, `/readyz` has a second line) | Live, but a revoked access and a termination do not reach them. | Refused with `Gateway is not ready, try again later`. Restart the gateway at once ([gateway.md](gateway.md#enterprise-modules)). | No loss. |
| `PII rule this version cannot read` (Enterprise: an enabled rule stored by a newer version, after a rollback or while servers run different versions) | Live. | A server that cannot read the rule refuses every session of the organization, also those the rule does not name; the user gets `Gateway is not ready, try again later`. Only that server's log names the cause and the rule's id (`tunnel: module check failed`). Delete the rule, by its id over the API (`PIIService.DeleteRule`) when the list of rules answers an error. | No loss: the gateway keeps the module's previous part. |
| `Credential issuer fails` (a module that issues a credential per session) | Live. | The session is refused with `dynamic credential failed` and ends with `error`; what other issuers gave it is released ([gateway.md](gateway.md#enterprise-modules)). | No loss. |
| `Password rotation fails` (Enterprise: the target refuses the new password, the login with it fails, or the result does not reach the server) | Not affected: a rotation starts only while no session of the resource is open in the pool. | Use the stored password, which stays the old one: the gateway sets the old password back on the target when the login with the new one fails. If setting it back fails too (**May be applied**), the target may hold the new password: sessions may fail to log in until a retry finds it, and owners and admins get an email at once ([Password rotation](https://docs.werbot.com/enterprise/rotation/#states-retries-and-email)). | No loss: the server stores the new password only after the gateway reports success, and the error never holds a password. A failed attempt is retried after 1 minute, then after 10 minutes; after 3 failures the state is **Failed** and owners and admins get an email. A result that never reaches the server is retried when its 2-minute lease expires, if the organization still has the function. If the license or the plan loses it while a rotation runs, the server refuses the result and the gateway sets the old password back ([plans](#a-function-leaves-a-plan-and-comes-back)). Each result is audited as `credential.rotate`. |
| `PII filter error` (an output filter of an Enterprise module fails: an error, a panic, no answer within 10 s at the start, or a message it cannot pass) | Only that session ends, with `pii_filter_failed`; nothing after the failure reaches the client, a terminal reads `PII filter failed` ([gateway.md](gateway.md#output-filters)). | Refused before the start with `PII filter failed`, reported as `pii_filter_failed`; a client that leaves meanwhile is no filter failure. | No loss; the recording holds only filtered output. `werbot_gateway_filter_failures_total` grows. |
| `API server of a cluster unreachable` (kubernetes resource) | An API request gets `503 werbot: kubernetes API unavailable` with the cause; a command gets the same or `werbot: the stream of the cluster broke`. The cluster may still have carried it out. The cluster session goes on. | Fail the same way; the resource shows `unhealthy` ([kubernetes.md](kubernetes.md#refusals)). | No loss. |
| `Answer of a cluster breaks off midway` | The client gets a broken answer; the session goes on. | Not affected. | The journal line has `error` `truncated`. |
| `Server unreachable during a cluster session` | API requests pass for up to 30 s in an open session, then get `503`. Running commands, watches and port-forwards go on; under `lock_mode` `strict` they end with `policy_stale`. | A new session, token or command is refused (`werbot: exec denied: the gateway is not ready, try again later`). | Journal lines and recordings wait in the gateway spool. |
| `Recording of a cluster command cannot be kept` | The command ends with `recording_unavailable`; a recording failure of the cluster session ends all its requests. | A command needs a writable spool and is refused with `the gateway is busy` while it is full. | No loss. |
| `Gateway instance with cluster commands stops` | A drain lets them run for `WERBOT_GATEWAY_DRAIN_TIMEOUT`, then ends them with `gateway_shutdown`; a lost instance closes them as `gateway_lost`. | Served by the other instances of the pool. | As the `Gateway instance` row. |
| `More than 32 open exec, attach and port-forward streams in a cluster session` | Not affected. | `429 werbot: too many open exec, attach and port-forward streams in this session`, shared by the `kubectl` processes of one token. | No loss. |
| `Shared memory for unread data of cluster commands used up` | Nothing is cut. A command with more than 160 KiB unread on one side waits, goes on when its data is read and ends with the idle timeout. | Open. | No loss. At most once a minute the gateway logs `WARN` `kubernetes: the memory for unread data of exec and attach is used up, commands wait until it is read` with the resource that holds most: look there for clients that read nothing and terminate their sessions. |
| `Memory for cluster commands used up` | Live. | `exec`, `attach` and `cp` get `503 werbot: too many commands run on this gateway, try again later`, before any approval; API requests and other sessions work ([scaling.md](scaling.md#resources)). | The refusal is a `deny` line in the journal. At most once a minute the gateway logs `WARN` `kubernetes: the memory for commands is used up, exec and attach are refused` with the user and the resource that have most commands: end their sessions, raise `GOMEMLIMIT` or add an instance. |
| `A cluster command ends while its client is behind` | Input, a terminal size or end of input that arrives after the end, while output is still on its way, or a client that takes nothing for 5 minutes after the end, can cost the tail of the output. The client reads an error, for example `werbot: the stream of the cluster broke`, never exit code 0. | Not affected. | Run the command again or check its result. |
| `Port-forward side takes no data` for 5 minutes while some waits | That forward ends; `kubectl` reports a lost connection. | Open. | The journal line says which side. |
| `Cluster check cannot confirm a right` (`users_unconfirmed`, `requests_unconfirmed`) | Not affected. | Served; a request the role does not allow is refused by the cluster. | The resource shows a warning ([kubernetes.md](kubernetes.md#resource-check)). |
| `Gateway restarts before its cluster check ends, or one of two probing instances succeeds` | Not affected. | A cluster without the needed rights can show `healthy` until the check ends, and stays `healthy` while another probing instance succeeds; requests are still refused by the cluster. | Old warnings and version of a cluster that no longer answers stay visible. |

## End reasons

- `closed`: normal end.
- `error`: the target or the channel failed, or the target of an `ssh` forward did not take the last input within 60 seconds ([connectors.md](connectors.md#when-the-local-program-leaves-a-forward)), or the session was refused right after its start, for example because the rules of a module changed at that moment ([gateway.md](gateway.md#enterprise-modules)).
- `internal_error`: a panic in a connector or front.
- `gateway_shutdown`: the gateway drained on SIGTERM.
- `gateway_lost`: the instance was silent for more than 2 minutes (after all replicas were down together, the check waits 2 minutes after the start), or it is online and does not know the session: it restarted, or its client left while the answer to the start was on its way. Its next heartbeat (every 15 seconds) ends such a session, but not in the first 2 minutes after the session start; nothing ran on the target in the second case. This reason is not final: a session whose gateway lost only its link can go on ([below](#a-gateway-without-a-link-to-the-server)), and an end that the gateway reports later replaces it. The recording is complete once the gateway has sent the rest, and a legal hold covers it up to then ([audit-export.md](audit-export.md#retention)). Two cases leave it incomplete. A gateway that is killed or loses its power loses what it had not written yet: up to 10 seconds or 64 KiB of each session, and the queries that still waited for their answer. A gateway that stops gives the sessions that it has to end up to 20 seconds, all together, to write the rest of their recordings to its disk, and gives up earlier when nothing gets there for 10 seconds. Only a very slow or a failing disk needs longer: a session with 37,000 waiting queries, the most that we measured, was written whole while each sync to the disk took 90 ms. What is not written in that time is missing, and the sessions keep `gateway_lost` without their counters. The integrity check of such a recording still passes, because it covers what the server received. The gateway logs `drain: sessions did not end after cancel` with the ids of the sessions and the `cause` (`no progress` or `time limit reached`). To avoid it, keep `WERBOT_GATEWAY_DATA_DIR` on a fast disk and stop a gateway when few sessions run, or raise `WERBOT_GATEWAY_DRAIN_TIMEOUT` so that more of them end by themselves; the stop timeout of the service has to grow with it ([gateway.md](gateway.md#readiness-shutdown-and-limits)). When the gateway does not run such a session any more and sessions of this kind are recorded, its page says that the last part of the recording may be missing, and the API has `end_unknown` for it, until the end arrives. The server cannot tell a session that never began on the gateway from one that lost everything, so both say it. The mark stays after retention has deleted the recording.
- `gateway_removed`: the instance was [deleted](gateway.md#what-a-removal-does) and had not confirmed the end of the session. The server sets it at the deletion. A gateway that hears only later that its instance is gone ends the session with this reason, which stays in its spool. The recording ends where the server got the last chunk.
- `recording_unavailable`: the recording cannot be kept, or 64 MiB of it are not yet sent to the server and the upload makes no progress. A session near that limit waits up to 15 seconds for the upload before that ([long transfers](gateway.md#long-transfers)). A file that was being transferred is then incomplete or missing. Input that the gateway still holds for the target is dropped. A session that ended for another reason has this one too when a part of its recording, also only the last one, could not be written; the gateway logs the other reason with `session: the recording is not whole`. The last part of the recording may be missing: the page of the session says so, and the API has `end_unknown`. A command inside a cluster session has this reason too when the recording of the cluster session failed; its own recording can be whole then.
- `input_overflow`: SSH clients had sent the gateway more than its memory limit for unread input ([scaling.md](scaling.md#resources)), and it dropped the input of this session. The target has the start of the input, without a gap, and sees a broken connection: over `tcp` and `telnet` a reset, not an end. A command that reads to the end, such as `cat > file`, leaves the part it got. The client exits without a status (`ssh` with 255). A connection to a remote forward breaks off the same way, and the forward goes on; the gateway logs the connection with its session and its address at the target. The same reason ends the sessions of a connection that the gateway closes because its client left the ends of too many channels unanswered while that limit was reached.
- `idle_timeout`: no traffic for the idle timeout.
- `max_duration`: the maximum duration passed.
- `terminated`: an owner, an admin or the session's own user ended it with Terminate ([web-terminal.md](web-terminal.md#terminate)), somebody deleted the gateway instance ([gateway.md](gateway.md#what-a-removal-does); the event `session.terminate` has the reason `gateway_removed`), or the user's membership was disabled ([sso.md](sso.md#disabling-a-member)); the user sees `Session closed: terminated`.
- `access_revoked`: the policy no longer allows the session: a binding, grant or lock changed, a grant or lock expired, or the member was disabled; or the [preset](apps-presets.md#choose-a-preset) of a site or the user's [role](apps-presets.md#roles) in its headers changed; or a module's rules changed under an agent's warm session ([agents.md](agents.md)).
- `logout`: the user signed out of the web application (`http` sessions).
- `module_unavailable`: the session requires an Enterprise module the gateway instance does not run or that is unavailable there.
- `pii_filter_failed`: the session's output filter (Enterprise PII masking) failed; nothing reached the client after it.
- `policy_stale`: the gateway lost its tunnel to the server for more than 60 seconds (checked every 5 seconds), and the organization uses `strict` lock mode or the [installation waits for its confirmation](#gateways-and-sessions-while-the-installation-waits).
- `support_access`: the [support access](support-access.md#when-access-ends) of the user came to the end of its time.

## Plans of organizations

A module can give each organization a plan ([usage.md](usage.md), [sdk.md](sdk.md#organizations-grants-plans-limits)). Without one, nothing in this section applies.

### The source of plans is down

Each server replica keeps the plan of every organization it asked for, with no expiry. It asks again after `werbot_org_plan_changed`, a license change or a reconnect of its `LISTEN` connection. A question waits at most 2 s, a failure is remembered for 5 s, and the server logs `org plan unavailable` with `org_id` and `cause` (`error`, `timeout` or `panic`).

- With a last known plan, that plan applies.
- Without one, for example after a restart, every licensed protection runs, changes of module settings answer `license expired`, no limit is applied, and the usage page shows no plan limits. Scheduled compliance reports and the hourly check of access reviews leave the organization out: no report is sent, no inactive member is disabled, no overdue review revokes and no campaign starts. They go on at the first hourly check after the plan was read. Reviewers can decide meanwhile. When that took more than two hours, the check adds the time to the deadlines of the open reviews, and a report that is more than 24 hours late disables nobody.
- Nothing is deleted because of a plan, also when a last known plan exists. `audit.retention` skips the organization (`audit retention: organization skipped`), and so does `ai.retention` (Enterprise, `ai: retention: organization skipped`). `recording.retention` still deletes what the organization's own settings and `retain_until` make due, and fails so that River runs it again. Months older than `WERBOT_AUDIT_RETENTION` are dropped as usual.
- Compliance reports wait, also when a last known plan exists, because they say how long audit events are kept. A scheduled one is tried again at the next hourly check and disables nobody until then. One made by hand answers `the plan of the organization cannot be read now, try again later`.

A source that hangs costs 2 s for each organization whose plan has to be asked, so a source of plans must answer from local data. After a `LISTEN` reconnect every plan is asked again, and a slow source then delays the gateway snapshots by minutes. A block or a removed member whose notification was lost during the reconnect reaches the gateways that much later. A source that fails at once causes no such delay.

A hanging source also slows `recording.retention`: a run reaches only some organizations, and the retries and later runs take the others. Nothing is deleted by an unconfirmed plan, and each organization's own recording retention keeps working for those a run reaches.

### The source answers again

A failed source is left alone for 5 s, and the next question about that organization asks it again. When that load succeeds, the server resends the gateway snapshots of the organization. Three gaps remain:

- Something has to ask for that organization's plan. Until then the gateway keeps what it has, at most until its tunnel stream is renewed (about 36 minutes), if the source answers then.
- The question has to reach the replica that holds the gateway's stream. A session start does; another request behind a load balancer may not.
- The new snapshot takes about 0.5 s plus the build. A session that starts in that time, also the one whose start was the question, runs on the old grants.

A person's session keeps the gates and filters it opened with until it ends, and so does an agent's exec. If an organization got moderation or PII masking while the source was down, its sessions opened during the outage and just after it are not moderated or masked. End them on **Sessions** with **Terminate** ([web-terminal.md](web-terminal.md#terminate)).

### A function leaves a plan and comes back

A function that the license has and the plan of an organization lacks acts for that organization like an unlicensed one. The other organizations are not affected. A [frozen plan](#a-frozen-plan) is different: it freezes settings, and what is configured keeps running. A change of the plan needs no restart.

| Area | While the plan lacks the function | When it returns |
| --- | --- | --- |
| Module pages and API | Settings can be read and removed; creating, changing, testing or turning one off answers `feature not licensed`. What is not removed stays. | They work again. |
| Module jobs of the organization | They wait and are tried again every hour. Only the job that takes the S3 legal hold of a released hold off the objects runs, and the one that repairs such a lock when a request to take it off got no answer. | They run within an hour. |
| SAML and LDAP sign-in | The login page does not offer the provider. A sign-in is refused before the identity provider or the directory is asked: an LDAP form answers `identity provider not found: not found` whatever the password is, the server logs `sso: ldap login refused: feature not licensed`, and the SAML start link and SP metadata address answer `404`, as for an unknown provider. The hourly check skips these members, so somebody disabled at the identity provider keeps the sessions. With [single sign-on required](sso.md#requiring-sso) and no other provider: only owners who have a password get in. An account that an identity provider created has none, and a password reset sends nothing. Before a plan or license change takes the last provider, make sure that an owner has a password; turning the requirement off does not help an owner without one. Members with no other way to sign in have no activity meanwhile: after 90 days a report schedule that disables inactive members disables them, and a review whose reviewers cannot sign in can fall overdue. See [enterprise.md](enterprise.md#organizations-and-plans). | Sign-in works, and members are checked again in the next window. SAML metadata is read again at the next daily run, so a certificate that the identity provider changed meanwhile can fail sign-ins for up to 24 hours. An owner can end that sooner: upload the current metadata as a file, then enter the URL again. Saving with the same URL does not read it. |
| SCIM and Shared Signals | SCIM requests and pushed Shared Signals events get `403`: SCIM cannot disable members, and a pushed event can be lost for good. A poll stream is not polled and keeps the status it had; its events wait at the transmitter, if it keeps them. Disable members by hand meanwhile. | Polling goes on. Waiting events up to 7 days old apply, older ones are refused. Start a full SCIM synchronization and compare the members with the identity provider. |
| Chat approvals | Messages for the organization are dropped, not sent later. Werbot closes its Slack connection and does not poll its Telegram bot, so a button press does not reach it. A press in Teams or to a Telegram webhook does not vote; Telegram may send it again. | New approvals are posted. Slack connects again and nothing is replayed. Telegram keeps the presses of a polled bot for 24 hours: they count then if the request is still open. A repeated press counts too. |
| Approval chains, tickets, on-call | A request under a chain is refused with `approval rule unavailable`. `require_ticket` asks for no ticket and on-call adds nobody. A pushed Jira event is refused. Werbot does not call the ticket system, so a closed ticket does not revoke its grant: [revoke the grant](jit.md#grants) by hand, or it lasts until it expires. | The rules apply to new requests. Werbot reads the tickets again: a grant whose ticket no longer meets the rule is revoked, a decision made in a ticket counts if the request is still pending, and a pending request from before whose ticket was not opened yet gets it. A request made meanwhile gets no ticket. |
| Access reviews | No campaign starts a run. Open runs are paused: reviewers cannot decide, and no overdue rule revokes. | One run per campaign for all missed periods. Each paused deadline moves by the paused time, to at least 24 hours ahead (`access_review.run.extend`). Both changes are seen at the hourly check ([access reviews](https://docs.werbot.com/enterprise/access-reviews/#plans-of-organizations)). |
| Scheduled compliance reports | No report, no mail, and no inactive member is disabled. | One report per schedule over the time since the last one (at most 400 days). A schedule that disables inactive members does so in the next report that is not more than 24 hours late: within an hour of the return when no report was missed, else in the report after the first one. That includes members who were inactive for 90 days only because the plan also lacked `saml` or `ldap` and they could not sign in. Delete such a schedule to prevent that, also while the plan lacks the reports: its option cannot be turned off then. An owner can enable a disabled member again on the **Members** page, one by one and within the plan's limit of active people. |
| AI assistant | No `risk` attribute, so auto-approval conditions that read it are false. Sessions that end meanwhile are not queued for a summary. | New approvals and sessions get them. |
| Moderation, PII masking, dynamic database users, password rotation | New sessions open without moderation or masking and get no database user of their own; no password is rotated. A rotation that runs when the function goes sets the old password back on the target. If that fails (the gateway logs `rotation: rotate failed` with `the target keeps the new password`), or if a rotation already waited for its retry in the state **May be applied** or after a lost result, the target keeps the new password, which only Werbot has, and sessions fail to log in until the function returns. To end that sooner, reset the password on the target and store it as the credential of the resource. Command explanations reach the LLM without the PII module's masking. Reports that wait in a gateway spool are refused and moved to `rejected/reports`; they are not sent again. A session that ends normally still drops its database user; users left behind by a stopped or killed gateway stay until the function returns. | New sessions are covered again. Open sessions keep what they started with. A rotation that was not finished is retried within an hour with the same new password. |
| Key stores (`kms`) | Keys of the organization in a store cannot sign (`key store unavailable`): `ssh_ca` sessions, certificates and enrollments fail. Its store settings cannot change; a store that no key uses can be deleted. | Signing works again. |
| Cloud secret stores | Sessions on a reference to the store are refused with `credential store unavailable`. | They work again. |
| SIEM sinks | The sink fails with `feature not licensed` and keeps its cursor; audit retention can drop undelivered events (`export.gap`). | Export goes on from the cursor. |
| MSP | The [children](msp.md#when-the-parent-loses-msp) stay, with their plans, and the quotas go on. The parent can list them and remove a quota. Creating a child, inviting its owner, setting a quota, entering and the usage report answer `feature not licensed`. An access that runs goes on, at most 4 hours. | They work again. |
| Recording retention (WORM) | Recordings that finish get no lock. Existing locks and legal holds keep working. Holds cannot be created, but released: the S3 legal holds that Werbot set then go off as usual. | New recordings are locked. Those that finished meanwhile never are. |

The key of the authorization server follows the license and not the plan. It keeps signing even when the organization whose store holds it loses `kms`. That organization then cannot change the store's settings; rotate the key to a built-in one ([ssh-ca.md](ssh-ca.md#rotation)). The same applies to the organization's CA keys.

The settings of a function that the plan lacks can be removed, but not changed or turned off ([enterprise.md](enterprise.md#organizations-and-plans) lists what cannot be removed). What is still in use stays: a key store with keys, a cloud secret store that a credential refers to, a review campaign with runs. Before a plan drops `kms`, rotate the keys out of the key store, or signing stops until you do.

### A frozen plan

A plan in the state `frozen` closes the settings of the organization, of the core as well as of the modules: a change answers `organization frozen`. Access is not touched:

- Everything can be read, and [exports of the organization](organization-data.md) can be started and downloaded.
- Open sessions go on and new ones start. `werbot login`, certificates, agent runs, access requests and their approval, terminating and moderating a session, revoking a CLI session or a grant, a user's own MCP connections and [locks](jit.md#locks) work. Owners approve, deny and revoke [support access](support-access.md), turn its [emergency access](support-access.md#emergency-access) off or on, and change [**MSP access**](msp.md#who-lets-the-msp-in).
- A parent can remove a [quota](msp.md#remove-a-quota) of its child.
- An owner can remove the settings of the own recording bucket. That deletes no recording and no object.
- What only takes access away works: removing a member, deleting a binding, a gateway instance or one's own SSH key, revoking a host, an agent profile or a join token of gateways and hosts. The rules of each stay, for example the second factor and the last owner. **Giving it back is a setting: no invitation, join token, agent profile, binding or SSH key can be made before the plan is active.** An invitation that was sent before the plan froze can still be accepted, within the limits of the plan. A removed member who comes back in another way, by signing in through a provider that lets new people in or by SCIM, is in no team any more, so the rules and locks of the old teams do not apply.
- Some protections of [Enterprise modules](enterprise.md#organizations-and-plans) can be removed or switched off, and **cannot be put back before the plan is active**: the approval chain of a policy, a moderation rule, a PII masking rule, a retention rule, the ticket rules of an approval policy, dynamic database users, password rotation, a recurring access review and a report schedule. A legal hold can be released, and a new one can be created. Removing the settings of a ticket system (saving an empty configuration) ends the check that takes access away when its ticket is closed, and turning off or removing an LDAP provider ends the check that signs out who left the directory; neither can be set up again before the plan is active. Before the [last provider](sso.md#the-last-provider) goes, an owner needs a Werbot password.
- Owners and admins can block a [tool of an MCP server](mcp-proxy.md#tool-pins), and approve one that was approved before and then changed. A tool that an admin blocked cannot be approved. One that was blocked and then changed before the server had this rule can be: that change erased who had blocked it.
- An owner can delete the organization, with the same confirmation and the same waiting time as always, and restore it. The plan is frozen after that as it was before.
- Everything else in members, teams, bindings, policies, resources, gateways and SSH keys is closed. Nobody can be taken out of a team, because a rule or a lock on the team would end for that person; remove the person from the organization as a whole, or create a [lock](jit.md#locks), which stops a person or a resource at once.

A plan that is not known freezes no core setting. If the source of plans fails later, the last known plan applies, also a frozen one.

## An organization that is not active

An instance admin can suspend or block an organization, and an owner or an instance admin can delete it. A deleted organization keeps its data until its purge begins. Each of these changes signs everybody out of the organization at once. Who signs in again gets:

| State | Works | Any other request answers |
| --- | --- | --- |
| Suspended | Reading, recordings included, for every member as far as the role allows. The owner starts and downloads [exports](organization-data.md), approves, denies and revokes [support access](support-access.md), turns its [emergency access](support-access.md#emergency-access) off or on, and changes [**MSP access**](msp.md#who-lets-the-msp-in). | `organization suspended` |
| Blocked | Nothing of the organization, for no role. [What stays open](#a-blocked-organization). | `organization blocked` |
| Pending deletion | An owner reads, exports and restores the organization. Other members see that it is being deleted and can read nothing. | `organization pending deletion` |
| Purge has begun | Nothing, for nobody | `organization is being purged` |

Reading makes nothing new: the list of the SSH CAs leaves out a CA that the organization never used, and the AI search of the audit log, which spends tokens, is closed.

**A suspension does not stop the owner from reading and exporting the data of the organization.** It stops access to resources and every change, except the decisions of the owners about [support access](support-access.md) and the settings of its emergency access and of **MSP access**. An owner of a suspended organization can still read its audit log, play its recordings and download all of it as an export, once a day and with a fresh second factor. The audit log has `org_export.start`, with the state of the organization in `organization_state`, and `org_export.download`.

Also refused: accepting an invitation (the link stays unused), a first sign-in through an identity provider that would make a member, a CLI, MCP or device login that was approved earlier, an agent run, a decision on an access request, a command approval, a new session, and the enrollment of a gateway or host (the join token stays unused). While a deletion, a suspension or a block is being made, an agent run, an enrollment, an approval or accepting an invitation can answer `organization is being changed, try again later`.

The gateways of the organization get an empty policy. Open sessions end with `access_revoked`, usually within about 2 seconds. Recordings of the ended sessions still upload, and certificate renewal goes on. Audit sinks go on sending, except while the organization is blocked. Recording retention, and the audit retention of a plan, wait while the organization is blocked or pending deletion and go on while it is suspended. `WERBOT_AUDIT_RETENTION` still drops whole months for all organizations. Mail about old gateway versions is not sent. Werbot Enterprise does not rotate passwords while the organization is not active: the passwords of the sessions that a suspension, a block or a deletion ended rotate after the organization is resumed or restored, once for each resource. If they must change sooner, set new passwords on those targets yourself, and store them in Werbot right after the organization is resumed or restored: without an admin credential a rotation has to log in with the stored password. A rotation that had already set the new password is still stored. After the purge nobody rotates them: [set new passwords yourself](organization-data.md#delete-the-organization).

Signing in, the second factor, the profile and the change to another organization work in every state, and so do the pages of an instance admin. Requests outside the RPC services answer `403` with the same text, a download of an export `409`. When the server cannot tell the state of an organization, it refuses the request as unavailable.

What an identity provider sends goes on, as far as it takes access away: disabling a member, ending sessions, removing somebody from a team, the way from admin back to member. What gives access is refused and is not made up for when the organization is active again:

- **SCIM** (Enterprise) answers `403` `organization is not active` to a new member, to enabling a member, to adding somebody to a team and to making somebody an admin. A request that adds and removes members of a group is refused as a whole, so its removals are not applied either until the provider sends them again. After the organization is resumed or restored, run a full synchronization at the provider.
- **Shared Signals** (Enterprise): an `account-enabled` is recorded as `rejected` for good, also when the provider sends the same event again. After the organization is resumed or restored, an admin enables that person on the Members page.

### A blocked organization

A block closes reading too. For every role, the owner and support included, any request about the organization answers `organization blocked`. These work:

- signing in and out, the profile, the second factor, and the change to another organization;
- the web UI shows a page with the reason; the API has it as `organization_state` in the answer of `AuthService/GetSession`;
- an owner opens the billing portal of Werbot Cloud: the subscription goes on, so an owner can cancel it;
- an instance admin opens the pages under **Instance**, also when the blocked organization is their own, and can resume it there.

What a block does to work that runs:

- Sessions end as with a suspension. **A gateway without a link to the server** does not learn of the block, nor of a suspension: with the [lock mode](jit.md#lock-mode) `strict` it ends its sessions 60 to 65 seconds after it notices the loss, with `best_effort` they go on until the link is back or their time is over. It opens no new session in either mode ([below](#a-gateway-without-a-link-to-the-server)).
- A download of an export stops within 5 seconds. The file is not complete; download it again when the organization is active or suspended. A download of any organization also stops when the server cannot read the state from the database twice in a row, about 4 seconds. An export that is being made goes on and can be downloaded then, before its 7 days are over.
- When the organization is an [MSP](msp.md), its accesses to its children end at once, and its requests that wait expire. The children are not blocked.
- Support access to the organization itself is closed with everything else, and can be used again after the block until its end.

What waits, and goes on by itself when the organization is active or suspended again:

- Audit sinks send nothing. The events stay and go out afterwards, unless `WERBOT_AUDIT_RETENTION` has dropped their month. `werbot_audit_sink_lag_seconds` has no series for these sinks meanwhile, and no alert is mailed.
- Recording retention, and the audit retention of a plan, delete nothing. The next run deletes what became too old in between.
- The emails and chat messages about access requests and command approvals, and the email about host certificates that expire soon. They go out within 10 minutes and one hour after the return. A request still expires in time; the email that says so is not sent.
- With Werbot Enterprise, tickets in Jira and ServiceNow: none is opened or written to.

A block does not reach what is outside Werbot: recordings in an [own bucket](organization-data.md#own-recording-bucket) stay readable to whoever has the keys of that bucket, and so does everything that was downloaded or sent before.

## An organization without an owner who can sign in

The server refuses changes of the members and of the identity providers that would leave no owner who can sign in ([sso.md](sso.md#the-last-provider)). It can still happen: the plan or the license loses the only provider, the provider is gone for good, or a directory disables the owners. Sessions that are open go on, and the settings stay as they are.

| Situation | Way back |
| --- | --- |
| An owner has an open session | That owner invites somebody as owner while the session lasts. |
| The provider does not answer | Wait for it, or repair it. It counts as a way to sign in, so `invite-owner` is refused. |
| The provider is gone for good, but still enabled in Werbot | An owner with a password or an open session switches it off or replaces it. Without one, only a change in the database by the operator does. |
| No password, no enabled provider that [counts](sso.md#the-last-provider), or every owner disabled | The operator runs [`invite-owner`](organizations.md#invite-an-owner-on-the-server) on the server. |

## A purge that waits

The hourly job `orglife.purge` [removes deleted organizations](organization-data.md#delete-the-organization) whose date has come, at most 5 minutes on one organization in a run. Something that forbids it before the first deletion leaves everything in place. Later it stops where it is, and the steps already done stay done. The server logs `the purge of an organization waits; this reason is logged once a day` with `org_id` and `reason`. The audit log of the installation has `organization.purge_blocked` with the same reason. Instance admins read it on **Instance, Audit log**. Without an instance admin who can sign in, look in the server log.

| `reason` | What to do | Next try |
| --- | --- | --- |
| `child_organizations` | The organization is the parent of [children of an MSP](msp.md#delete-a-child-or-a-parent). Delete them; the purge goes on after theirs have ended. | In a day |
| `legal_hold` | Restore the organization, release the hold, delete it again. An instance admin resumes it when an instance admin deleted it. In a Community build, see [legal holds after a move back](organizations.md#legal-holds-after-a-move-back-to-community). | In a day |
| `legal_holds_unreadable` | The holds could not be read, from the module or from the table `ee_legal_hold`. The server log has the cause. | In an hour |
| `retention` | The storage of the installation keeps recordings longer. | When the retention ends |
| `retention_unreadable` | The lock configuration of the bucket could not be read. Check `s3:GetBucketObjectLockConfiguration`. | In an hour |
| `storage` | The recording storage did not list or delete. Check it and its [permissions](scaling.md#session-recordings). | In an hour |
| `former_storage` | See [below](#a-former-storage). | In an hour |
| `no_other_owner` | No other organization that is not being deleted has an owner who can sign in. Restore one, or create one whose owner accepts the invitation. | In a day |
| `last_admin_organization` | No instance admin could manage the installation from another organization. Verify the domain of an instance admin's email there, or make a member there an instance admin who signs in with a password ([organizations.md](organizations.md#make-a-user-an-instance-admin)). | In a day |
| `last_account` | No account would be left. Set up another organization with an owner who accepts. The data deleted by earlier steps is gone; the organization and the accounts stay. | In a day |
| `signing_key` | The organization's key store holds the OAuth signing key. Restore the organization, [rotate the key](ssh-ca.md#rotation) to a built-in one, delete again. | In a day |
| `export_running` | An export waits or runs, or was cut off less than about 6 hours ago. It ends by itself. | In an hour |
| `jobs_running` | A job of the organization still runs. | In a minute |
| `tables` | A table refers to Werbot tables in a way that stops the deletion, often a table of your own ([database-roles.md](database-roles.md#policies)). | In an hour |
| `module_hook` | See [below](#a-module-that-fails). | In an hour |
| `error` | Anything else. The server log has the cause. | In an hour |

Restoring works only while `purge_started` in the event is `false`. After that release a hold [with SQL](organizations.md#legal-holds-after-a-move-back-to-community). A new deletion starts the 30 days again.

Name the storage of the installation the same way on every server (same endpoint, same directory). Two names count as two storages, and a purge waits for the one a server cannot see. Once the purge has emptied the storage under the new name, [give up](#a-former-storage) the old name.

### A module that fails

Before it deletes anything, the purge lets each module clean up what it keeps elsewhere. With Werbot Enterprise, `worm` turns off the S3 legal holds that Werbot set and that released holds left on recordings. A module that fails holds the purge back. Once a day the server log names the module, its error and the end of the wait, and `organization.purge_blocked` has `modules` and `waits_until`.

When a module has only failed for seven days, the purge goes on without it. The seven days count while the purge keeps calling the module. After more than two days without a call, for example while a legal hold stops the purge or no server runs, they start again.

The purge then writes `organization.purge_hook_failed`. `organization.purged` names the module in `hooks_failed`, has what it named last in `modules_left`, and `modules_left_complete` is `false`. What the module would have removed stays. For `worm` these are S3 legal holds: the bucket of the installation keeps their objects, they are counted in `objects_locked`, and the owner of the bucket removes the legal holds ([Legal holds that stay](https://docs.werbot.com/enterprise/worm/#legal-holds-that-stay)). Legal holds in an own bucket stay too and are not counted. An active legal hold has no such limit.

### A former storage

The installation may use another storage than the one a recording or export was written to, for example the file system before S3. The purge then does everything else and stays unfinished. Nothing says `organization.purged` until you choose one of two ways:

- Set the old storage again, on every server, until `organization.purged` is there: the next hourly run empties it. This changes the storage of all organizations. Meanwhile recordings and exports in the present storage cannot be read, and new recordings go to the old one and cannot be replayed after you change back. Do it when no session is recorded.
- Give it up. Nothing there is deleted. Delete the objects under the prefixes that the event names yourself. Recordings of version 1.2 and older are not encrypted and stay readable there. Run this with the environment of the server and the email of an instance admin (Enterprise: `werbot-server-ee`):

```sh
werbot-server purge-leave-storage --organization <id> --storage <store> --by <email of an instance admin>
```

`<store>` is the field `store` of the list `stores` in `organization.purge_blocked`, for example `fs`, `s3` or `s3:https://host/bucket`. With the compose files: `docker compose exec werbot /werbot-server purge-leave-storage …`.

The command writes `organization.purge_storage_left`. The purge goes on without that storage at its next run, and `organization.purged` names it in `left`.

Werbot does not keep track of a former storage of the same kind, another bucket or another directory. Copy its objects before you change the configuration ([configuration.md](configuration.md#session-recordings)). What stays there of an organization that is purged later is not deleted, and `organization.purged` does not name it: delete it there yourself.

## A recordings bucket that does not answer like S3

S3 sends an `ETag` header with each object that it stores or returns. When the recordings bucket of the installation answers a write or a read with success but without this header, the server counts it in `werbot_recording_store_unusual_answers_total` ([scaling.md](scaling.md#metrics)) and logs a warning, once a minute for each operation: `the recordings storage answered without the marks of S3`, with `operation`, `status` and `content_type`. Nothing else changes: Werbot takes the answer for a success.

So the counter can mean that recordings are not stored. Check what stands between the server and the storage: a proxy, a load balancer or a login page that answers `200` with a page of its own while the storage is away. A `content_type` of `text/html` is a sign of that. Then play a recording that was finished in this time: it is complete when it plays to its end as verified. If the storage itself leaves the header out and recordings play as verified, nothing is lost.

## A restored backup and a copy of the database

Two rules, before you restore or copy anything:

1. **Stop every server before you restore into its database.** Werbot compares only when it starts. A server that runs goes on with what it finds, and deletes files by what a database of yesterday says.
2. **If you are not sure which case you have, set [`WERBOT_OUTBOUND=off`](configuration.md#server-werbot-server-server-werbot-server-migrate) before the first start.** It is never wrong; it costs one more start and sometimes the [command](#confirm-the-installation). Versions before 1.3 do not know this variable.

**There are copies that Werbot does not notice.** There rule 2 is a must:

- a restored snapshot of a disk or of a managed PostgreSQL, a point-in-time recovery, a clone of a volume or a `pg_basebackup`, when `WERBOT_PUBLIC_URL` stays the same: for Werbot this is the database it knows;
- only the data of a dump (`pg_restore --data-only`), loaded into the tables that the installation already has;
- a backup from before the installation ran on 1.3: it has no record to compare with, so the server takes it for the installation.

With the variable the server does nothing by itself until you remove it and start the server again. The steps are in [Restore a snapshot or an older backup](#restore-a-snapshot-or-an-older-backup).

In all other cases the server finds out by itself. It records in the database where it runs: the number of the PostgreSQL cluster, the numbers of the database and of the table `installation`, and the host name and port of `WERBOT_PUBLIC_URL`. When one of them is another one at a start, the server cannot know whether this is the installation, restored or moved, or a copy beside it. It starts stopped and waits until an operator [confirms the installation](#confirm-the-installation).

This holds from the setup on, also when all accounts were deleted later. Until the first account is created there is nothing that a copy could do twice: the server records the new values, logs `installation is not set up yet: another database or address is recorded` with what has changed, and works. `WERBOT_OUTBOUND=off` stops it at any time. If the very first start had this variable, the server also waits without it: create the first account, then confirm the installation.

If PostgreSQL does not let Werbot read the number of its cluster, the server works and logs `cannot read the PostgreSQL cluster number, a copy of the database is harder to notice`. The other values still count. The page **Instance, Settings** says so too. On such a PostgreSQL set `WERBOT_OUTBOUND=off` before you start a server on any copy or restored backup.

### If a server waits right now

Take your time: jobs and mail stay in the queue, nothing is deleted, and for 8 hours most gateways on other hosts can come back by themselves. The page **Instance, Settings** and the log line `installation is not confirmed` (`changed`, `recorded_address`, `address`) say what is different.

A server that runs and logs `this is not the confirmed installation any more: the next start of the server will stop` does not wait: it works and deletes. If somebody has restored a backup under it, stop every server at once and go on with [Restore a backup](#restore-a-backup). After a major upgrade of PostgreSQL confirm.

| What happened | What you do |
| --- | --- |
| The address is wrong: a typing error, or one replica has another one | Correct `WERBOT_PUBLIC_URL` and start the server again. Do not confirm |
| You changed the address on purpose, or moved the installation and turned the old server off for good | [Confirm](#confirm-the-installation) |
| PostgreSQL got a major upgrade (`changed` is `cluster`) | [Confirm](#confirm-the-installation) |
| You restored a backup | Steps 2 to 4 of [Restore a backup](#restore-a-backup), then confirm |
| It is a copy beside the original, or you do not know | Do not confirm. Find out first where the original runs |

### What a stopped server does

| Part | While the server waits |
| --- | --- |
| UI, API, sign-in, license | Work. What a person asks for still happens, also outside: a sign-in asks the identity provider, and saving a bucket checks it. |
| Background jobs | Wait in the queue: mail, chat messages, audit export, tickets, deletions by age and purges. A forgotten password cannot be reset by email. |
| Checks of identity providers | Wait too: the [recheck](sso.md#disabling-a-member) and the polling of Shared Signals. Somebody whom the provider has disabled keeps the sign-in to the UI until the server goes on. |
| Sessions | None starts. The user reads `Werbot is waiting for its operator to confirm this installation, contact your administrator`. In the first half minute after a start of the server it can still be `Gateway is not ready, try again later`, until the gateway has asked the server again. Open ones: [below](#gateways-and-sessions-while-the-installation-waits). |
| Gateways on other hosts | Are refused, also new ones. Their certificates are not renewed. |
| `werbot host enroll`, `werbot host renew` | Work. |
| Shared Signals events that are pushed to the server | Are taken with `202` and applied in this database. The sender does not send them again, so the original does not get an event that reached a copy. |
| `/healthz`, `/readyz` | Answer 200: the server can serve the UI. |

Everybody who is signed in sees a banner. The server logs `installation is not confirmed: sessions, mail, background jobs and deletions are stopped` at the start and once an hour, with what has changed and the command. For an alert use the metric `werbot_outbound_stopped` ([scaling.md](scaling.md#metrics)).

### Confirm the installation

An [instance admin](organizations.md#instance-admins) answers for the confirmation, and whoever has the configuration of the server runs it. The command works in the database, so it needs no running server. With the compose files:

```sh
docker compose run --rm werbot installation confirm --by <your email>
```

The first run changes nothing and exits with 1. It shows what has changed and what a confirmation sets off: the emails and jobs in the queue, organizations that are due for their deletion, resources that can get a new password, and gateways that you have to connect again. The last line is the command with a code. Read the list, then run the command again with the code:

```sh
docker compose run --rm werbot installation confirm --by <your email> --accept <code>
```

- **Use `run`, not `exec`.** `run` reads `.env` as it is now. A container that runs still has the old address. The line that the command prints begins with `werbot-server`: with Compose write `docker compose run --rm werbot` in its place. In the [cluster example](scaling.md#cluster-example) it is `docker compose -f docker-compose.cluster.yaml run --rm server`, without Docker `werbot-server` with the environment of the server, in Kubernetes a `Job` with the image and the environment of the server, `args: ["installation", "confirm", "--by", "<your email>"]`, `restartPolicy: Never` and `backoffLimit: 0`. The first run ends with exit code 1, and without these two Kubernetes repeats it. The code is in `kubectl logs`. The Enterprise binary is `werbot-server-ee`.
- **The code fits this one change.** After another change it is refused, and the command prints the new one. So do not put the command into a start script: it would not confirm the next change anyway.
- **A stopped server goes on by itself** within 10 seconds, and gateways connect again within about a minute. No restart is needed.
- **With `WERBOT_OUTBOUND=off`** the command works, but the server waits until you remove the variable and start it again.
- **An older database.** The command does not apply migrations. If it says that the database has not been updated, the server has to start once first. **On a restored backup or a copy only with `WERBOT_OUTBOUND=off`**: without it that start takes the database for the installation and works at once ([steps](#restore-a-snapshot-or-an-older-backup)).
- The audit log of the installation has [`installation.confirm`](organizations.md#audit) with the person and the values before and after.

### When a server stops

| Case | What the server does | What you do |
| --- | --- | --- |
| Another database or address before the first account is created, without `WERBOT_OUTBOUND=off` | Works | Nothing. Give all replicas the same address before the setup |
| Restart, update of Werbot, minor update of PostgreSQL, `VACUUM FULL`, `REINDEX` | Works | Nothing |
| A physical replica of PostgreSQL takes over | Works | Nothing |
| `http` to `https` on the default ports, another case of the host name, a default port written out, another `WERBOT_WEB_URL` | Works | Nothing |
| The disk with the database moves to another host, same address | Works | Turn the old server off for good: Werbot does not notice when both run |
| A dump restored into a new database or a new cluster, a database made from a template | Waits | [Check it, then confirm](#restore-a-backup). Do not confirm a [copy](#run-a-copy-beside-the-original) |
| `pg_restore --clean` into the same database | Waits | The same. It reports errors for the partitions of the audit log, so a new database is better |
| Another host name or port in `WERBOT_PUBLIC_URL` | Waits | [Confirm before the start](#move-the-installation-or-change-its-address) |
| One replica with another `WERBOT_PUBLIC_URL` than the others | Only this replica waits | Give it the same address |
| `pg_upgrade`, also as the major upgrade of a managed PostgreSQL | Works until its next start, which waits | [Confirm right after the upgrade](upgrading.md#upgrade-postgresql) |
| A physical copy with the same address, or a backup from before 1.3 | Works | `WERBOT_OUTBOUND=off` before the first start |

### Restore a backup

This is for a dump of 1.3 or newer. With `WERBOT_OUTBOUND=off` follow the [next section](#restore-a-snapshot-or-an-older-backup) instead. Stop every server, then restore. A dump does not have the database roles. On a PostgreSQL server that Werbot has not used yet, run the [SQL for the roles](database-roles.md#without-createrole) in the new database before `pg_restore`. Without them `pg_restore` reports errors and leaves out the row-level security policies.

1. Start the server and look at its log. It must say `installation is not confirmed`: the server waits, so nothing is deleted and no mail goes out while you do the next steps. If the line is not there, stop the server at once and go on with [Restore a snapshot or an older backup](#restore-a-snapshot-or-an-older-backup).
2. Set the legal holds and the longer retentions that came after the backup again. Retention deletes recordings by what this database says, in own buckets too. With Werbot Enterprise, the release of a hold, also one that waited in the backup, can turn off an S3 legal hold that somebody else set on the same object after the backup, because Werbot goes by its notes of that day: let the owner of the bucket check these after the release and set them again.
3. Under **Instance, Organizations**, resume the organizations that were restored after the backup, then set their legal holds and retentions. The purge runs every hour and deletes an organization whose date has come, although it lives on in the original. A purge that had begun in the backup cannot be stopped: it goes on after the confirmation.
4. An organization that was deleted after the backup is back, with its data key. Delete it again.
5. [Confirm the installation](#confirm-the-installation). The jobs and the emails that waited in the backup run then.
6. Connect the gateways on other hosts again that stay offline: each one that renewed its certificate after the backup. When the backup is older than 16 hours, these are all of them ([how](#connect-a-gateway-again)). When it is older than a day, the banner and the log may have no line about them. A gateway that joined after the backup is in no list. Connect it again too: this database does not know it, and a session that still runs there ends about a minute after the confirmation ([gateway.md](gateway.md#what-a-removal-does)).
7. The [audit export](audit-export.md#after-a-move-to-another-postgresql) goes on by itself. If a server ran while the database was replaced, reset every sink to the time of the restore.

### Restore a snapshot or an older backup

1. Stop every server before the restore, also when a provider restores in place. Set `WERBOT_OUTBOUND=off` in `.env`, on every replica, and start the server. Its log must say `WERBOT_OUTBOUND is off`.
2. Do steps 2 to 4 of [Restore a backup](#restore-a-backup).
3. After a backup from before 1.3, or when the address has changed as well, [confirm the installation](#confirm-the-installation). Otherwise the command says that there is nothing to confirm.
4. Remove `WERBOT_OUTBOUND` and start the server again, for example with `docker compose up -d --wait`. The jobs and the emails that waited run then.
5. Do steps 6 and 7 there.

### Move the installation or change its address

Confirm before you start the server, and it does not stop at all.

**Another address, same database**

1. When the host name changes, let the gateways on other hosts deliver their recordings while the old address still works: wait until nobody works on them and [`werbot_gateway_spool_bytes`](gateway.md#recordings) is 0, then stop them. A stop ends their sessions. [What is left](#connect-a-gateway-again) stays on their host and does not reach the server later.

   A gateway from `docker-compose.gateway.yaml` has no metrics unless you set `WERBOT_GATEWAY_HTTP_ADDR`. This command lists what it has not delivered yet, and prints nothing when all of it has arrived:

   ```sh
   docker run --rm -v werbot-gateway_gateway-data:/data:ro busybox \
     find /data/gateway-data/spool -type f ! -path '*/rejected/*'
   ```

2. Set `WERBOT_PUBLIC_URL`, and `WERBOT_WEB_URL` if you use it, in `.env`. The running server does not notice.
3. Run the [command](#confirm-the-installation), read what has changed, and run it with the code.
4. `docker compose up -d --wait`. Replace all replicas at once: one that restarts with the old address stops.
5. When the host name has changed, [connect](#connect-a-gateway-again) every gateway on another host again. They keep dialing the old name.

What else knows the old address:

- **From `WERBOT_WEB_URL`** (without it, from `WERBOT_PUBLIC_URL`): the redirect URI `/api/oidc/callback` at identity providers and `/api/mcp-upstream/callback` at the OAuth apps of MCP servers. With Werbot Enterprise also the entity ID and the ACS URL of SAML, the base URL of SCIM, the address that Shared Signals events are pushed to, the callbacks of Jira and of [linked accounts](https://docs.werbot.com/enterprise/chatops/#linked-accounts), the messaging endpoint of the Teams bot and the webhooks of Jira and Telegram. Save the Telegram channel again to move its webhook.
- **Passkeys** belong to the host name of `WERBOT_WEB_URL` and do not work under another one. Whoever has only a passkey needs TOTP or recovery codes before the change ([mfa.md](mfa.md)).
- **From `WERBOT_PUBLIC_URL`:** the issuer and the key address of the tokens for secret stores and cloud providers ([vault.md](vault.md#jwt), [gateway.md](gateway.md#workload-identity)), and the URL of MCP clients ([mcp-remote.md](mcp-remote.md)). People sign in again with `werbot login --server <new address>`.
- **SSH hosts** renew their certificates at the address they were enrolled with. Keep the old name pointing at the server, or enroll them again ([ssh-ca.md](ssh-ca.md#enroll-a-host)).

**Another host, with a dump**

1. When the host name changes too, do step 1 above. Stop the old server and leave it off. Make the [backup](upgrading.md#backup) of the database and the data volume, and take `.env` with you: without `WERBOT_SECRET_KEY` the backup cannot be decrypted.
2. On the new host start only PostgreSQL, with the compose files `docker compose up -d --wait postgres`. Run the [SQL for the roles](database-roles.md#without-createrole) in the database: the command of step 3 needs them. Restore the database with `pg_restore` and the data volume with the command under [Backup](upgrading.md#backup). Use the same version of Werbot.
3. Run the [command](#confirm-the-installation) there, then start the server. When the host name has changed, go on with step 5 above. The [audit export](audit-export.md#after-a-move-to-another-postgresql) goes on by itself.

Take less than 8 hours from the stop of the old server to the start of the new one, or gateways on other hosts have to be connected again. Within 16 hours after that start they renew their certificates at the new server, and the old one does not know them any more: to go back to it you would have to connect them again.

### Run a copy beside the original

To look at the data, start the copy and **do not confirm it**. A physical copy with the same address and a backup from before 1.3 need `WERBOT_OUTBOUND=off` before the first start; if you are not sure, set it. What people do in the UI of the copy still goes outside.

If the copy has to run sessions and jobs, do all of this before you confirm it or remove `WERBOT_OUTBOUND`:

1. Give the copy a storage of its own, of the same kind: another `WERBOT_RECORDINGS_S3_BUCKET` or another `WERBOT_DATA_DIR`. A server deletes files by what its database says, and nothing ties a bucket or a directory to one installation. With another kind of storage a purge in the copy waits for the [former storage](#a-former-storage).
2. Take the own buckets of the organizations out of the copy. **Never run this in the original.** Without these settings the copy sends nothing to those buckets. What lies there stays and cannot be opened in the copy, and new recordings go to the storage of the copy. Do not set the same bucket again in the copy. With Werbot Enterprise a purge in the copy can wait seven days for [`worm`](#a-module-that-fails), when recordings of a released hold lie in such a bucket. Run the SQL in the database of the copy as the user of `WERBOT_DATABASE_URL`; with the compose files: `docker compose exec postgres psql -U werbot werbot`.

   ```sql
   BEGIN;
   SET LOCAL ROLE werbot_system;
   DELETE FROM org_storage;
   COMMIT;
   ```

3. Put the copy in a network where it reaches only its own database and storage. Elsewhere it delivers to the audit sinks, sends waiting mail and chat messages, uses the refresh tokens of identity providers and takes Shared Signals events away from the original. Its gateway, also the built-in one of the compose file, can change passwords on targets and end dynamic database users of the original.

Never let the address of the original point to a confirmed copy. A gateway that renews its certificate there belongs to the copy, and the original refuses it until you connect it again.

### Gateways and sessions while the installation waits

This is about gateways on other hosts. The sessions of the built-in gateway, web terminals and [relayed](gateway.md#relay) connections end with the restart of the server, as always.

**Open sessions** end with `policy_stale` 60 to 65 seconds after the gateway has lost its connection to the server, with both [lock modes](jit.md#lock-mode). To keep them, confirm within 30 seconds of that moment. When the server was away for longer than a minute, for example for a restore, those that still run end within about 40 seconds after it starts and waits: to keep them, confirm before that start. A gateway older than 1.3 goes by its lock mode, and so does one that cannot reach the server because the host name has changed.

| Client | What it shows when the session ends |
| --- | --- |
| SSH terminal, command, SFTP, `werbot connect` | `Session closed: Werbot is waiting for its operator to confirm this installation, contact your administrator` |
| A PostgreSQL client, also behind `ssh -L` | `FATAL 57P01` with the same text ([databases.md](databases.md#messages-copy-and-limits)) |
| Another client behind `ssh -L`, a session through `ssh -R` | No text, only the closed connection |
| Another database client behind `werbot connect` | The closed connection. The window of `werbot connect` has the text |

**Revoked access** is stored at once and reaches these gateways when the server goes on. The UI says so after each such change, and the API answers with the header [`Werbot-Not-Delivered`](api-stability.md#http).

**Certificates.** Confirm within 8 hours. A gateway renews its certificate 8 hours before it ends, so some can come back for up to 24 hours, but only the first 8 are certain. The banner, the log (`gateways_until`) and the command name the time of the first certificate that ends. A gateway whose certificate has ended stops with `gateway certificate expired`.

#### Connect a gateway again

Do this after the confirmation, for each gateway on another host whose certificate has ended or that stays offline on the page **Gateways** or is gone from it, and for every one after a new host name.

1. Create a join token in the pool and set it as `WERBOT_GATEWAY_JOIN_TOKEN` on the host of the gateway: in `.env` beside the compose file, in `/etc/werbot/gateway.env` with a package. When the host name has changed, set `WERBOT_GATEWAY_SERVER_URL` in the same place to the new address.
2. Stop the gateway and delete `gateway.json` in its data directory. While the certificate there is valid, the gateway reads neither the token nor the address.
3. Start the gateway so that it reads the new settings. With Compose use `up -d`, because `restart` keeps the old environment.

With `docker-compose.gateway.yaml`, steps 2 and 3 are these commands. The image has no shell, so `busybox` deletes the file in the volume:

```sh
docker compose -f docker-compose.gateway.yaml stop
docker run --rm -v werbot-gateway_gateway-data:/data busybox rm /data/gateway-data/gateway.json
docker compose -f docker-compose.gateway.yaml up -d
```

With a package:

```sh
sudo systemctl stop werbot-gateway
sudo rm /var/lib/werbot/gateway/gateway.json
sudo systemctl start werbot-gateway
```

The old instance disappears from the list by itself a day after its certificate has ended.

The gateway is a new instance then. The server refuses the session ends and the rest of the recordings that it had not delivered as the old one. The gateway moves them to `spool/rejected/<session id>` in its data directory and logs `spool: session refused, moved to rejected` with `session_id` and `path`. They stay on that host. Werbot does not send them again and has no supported way to bring them in, so the end and the last part of the recording of each of these sessions are missing on the server. The list of the active sessions shows them as [**Gateway offline**](#a-gateway-without-a-link-to-the-server) until the old instance disappears.

## A gateway without a link to the server

With `best_effort`, the sessions of a gateway go on while it has no link to the server, unless the server [waits for the confirmation of the installation](#gateways-and-sessions-while-the-installation-waits). After 2 minutes the server ends them with `gateway_lost`, but it does not know whether they are over. Until the gateway is back:

- They stay in the list of the active sessions, marked **Gateway offline**, and the dashboard counts them on their own. In the API they have `gateway_away`.
- A person can still terminate them ([web-terminal.md](web-terminal.md#terminate)), and a sign-out by the identity provider, a removal of the member or the end of support access asks for their end too. The server keeps the request and sends it with every heartbeat of the gateway, on any replica, until the gateway has ended the session.

The first heartbeat of the gateway decides about each session. One that still runs is open again: `ended_at` and `end_reason` are empty, and the event `session.found` is written. Any other keeps `gateway_lost`, unless the spool of the gateway still has its end: that end then replaces it, with the reason, the command, the exit code and the counters. A gateway whose version the server refuses opens none again, but those that it does not run any more are over. An instance that never comes back leaves its sessions as they are until it is deleted, which happens by itself 24 hours after its certificate expired.

The events of such a session are `session.start`, `session.end` with the reason `gateway_lost`, `session.found`, and `session.end` with the real reason. A second loss adds another pair. A session that ended meanwhile has no `session.found`, only the two `session.end`.

A database that hangs can do the same to a gateway that is online. When the server could not store a heartbeat for more than 2 minutes, sessions that go on end with `gateway_lost`, and the next heartbeat that it stores opens them again, with `session.found`. A session that starts right after the gateway has sent a heartbeat is missing in it. That does not end the session while it is younger than 2 minutes, so a heartbeat may wait that long for the database. Only when several heartbeats in a row are slow, one can wait longer. Then such a session ends with `gateway_lost` although it goes on, and the next heartbeat opens it again, with `session.found`. A gateway whose version is refused opens none: there it counts as over, nobody can terminate it, and its real end replaces `gateway_lost`.

`recording.retention` leaves the recording of such a session alone until the session is over or the instance is deleted.

The deletion of an instance that is offline ends these sessions in the list, not on the gateway, which ends them when it is back ([gateway.md](gateway.md#what-a-removal-does)).

## How Werbot protects data

- Only idempotent operations are retried, through the spool: a chunk by `seq`, `FinishRecording`, `EndSession`.
- A gateway sends its session ends one at a time. When they come faster than the server takes them, they wait on the disk of the spool; `WERBOT_GATEWAY_SPOOL_MAX` does not count them.
- The session id stays in the heartbeat until `EndSession` is delivered, so the reason is not overwritten by `gateway_lost`.
- HTTP/2 ping detects a half-open tunnel; a tunnel call has a 10 s deadline; queries have `statement_timeout`.
- Refused connections are reported with the next heartbeat; they are kept in memory and lost if the instance is killed.

## Durability recommendations

- Keep the gateway spool on a persistent disk: a PVC in Kubernetes, a named volume in compose.
- Run PostgreSQL with replication and `synchronous_commit = on`.
- Enable versioning on the S3 bucket.
- WORM storage for recordings is an Enterprise feature.
- Back up as described in [upgrading.md](upgrading.md#backup) and keep a copy of `WERBOT_SECRET_KEY` apart from the database backup.
