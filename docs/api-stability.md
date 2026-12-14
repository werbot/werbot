# API stability

From `v1.0.0` Werbot keeps the surface below compatible across every `1.x` release. A minor release may add to it; it does not remove, rename or change the meaning of anything in it. Clients ignore what they do not know: unknown fields, enum values, JSON keys, query log kinds and event fields.

## Stable surface

### werbot.v1

The public API of the server, package `werbot.v1` (`proto/werbot/v1`), served over Connect, gRPC and gRPC-Web at `/werbot.v1.<Service>/<Method>` on the server's HTTP address. Every service, method, message, field and enum value of the package is covered.

| Service | File |
| --- | --- |
| `AccessService` | `access.proto` |
| `AccessRequestService` | `access_request.proto` |
| `AgentService` | `agent.proto` |
| `AgentProfileService` | `agent_profile.proto` |
| `ApprovalPolicyService` | `approval_policy.proto` |
| `AuditService` | `audit.proto` |
| `AuditSinkService` | `audit.proto` |
| `AuthService` | `auth.proto` |
| `CAService` | `ca.proto` |
| `CertService` | `cert.proto` |
| `CLISessionService` | `cli_session.proto` |
| `GatewayService` | `gateway.proto` |
| `GatewayEnrollService` | `gateway.proto` |
| `HostService` | `host.proto` |
| `IdentityProviderService` | `identity_provider.proto` |
| `LicenseService` | `license.proto` |
| `LockService` | `lock.proto` |
| `MCPToolService` | `mcp.proto` |
| `MCPUpstreamService` | `mcp.proto` |
| `MemberService` | `member.proto` |
| `MFAService` | `mfa.proto` |
| `MFAChallengeService` | `mfa.proto` |
| `OAuthConsentService` | `oauth.proto` |
| `PolicyService` | `policy.proto` |
| `ResourcePresetService` | `preset.proto` |
| `ProfileService` | `profile.proto` |
| `ResourceService` | `resource.proto` |
| `SecretStoreService` | `secret_store.proto` |
| `SessionService` | `session.proto` |
| `SettingsService` | `settings.proto` |
| `SSHKeyService` | `ssh_key.proto` |
| `SystemService` | `system.proto` |
| `TeamService` | `team.proto` |

`AuditSinkService.ListSinkKinds` lists every registered sink kind with its formats and license feature: the core kinds `webhook`, `syslog` and `otlp`, and the kinds of modules. `AuditSink.kind` matches `^[a-z][a-z0-9_]{0,31}$` and `format` is one of `ocsf`, `native`, `cef` and `leef`. A core kind uses `config`; any other kind sends `config` empty and uses `config_json`, a JSON object of at most 16384 bytes. It is compacted and stored as `jsonb`, so `List` returns the same members, but key order and whitespace may differ from the request. A sink whose kind is no longer registered is listed and can be deleted; `Create`, `Update` and `Reset` answer `unknown sink kind`, and `Test` reports it.

### gateway.v1

The tunnel between a gateway instance and the server, package `gateway.v1` (`proto/gateway/v1`): `TunnelService` and its messages. It is frozen like `werbot.v1`, so a gateway of the previous minor release keeps working ([Version skew](#version-skew)). Methods: `Connect`, `AuthenticateUser`, `StartSession`, `EndSession`, `PinHostKey`, `RenewCertificate`, `UploadRecordingChunk`, `FinishRecording`, `RequestApproval`, `GetApproval`, `RecordDenial`, `Stream`, `CreateMFAChallenge`, `VerifyMFATOTP`, `GetMFAChallenge`, `GetWriteCredential`, `GetProbeCredential`, `ReportMCPTools`, `RefreshCredential`, `SignTargetCert`, `GetSecretStoreAuth`, `IssueWorkloadJWT`, `IssueWorkloadCert`, `ModuleCall`.

### Resource configs

The `config` of each resource type is a message of its connector package ([connectors.md](connectors.md)): `werbot.connector.ssh.v1`, `werbot.connector.tcp.v1`, `werbot.connector.udp.v1`, `werbot.connector.telnet.v1`, `werbot.connector.postgres.v1`, `werbot.connector.mysql.v1`, `werbot.connector.redis.v1`, `werbot.connector.mongodb.v1`, `werbot.connector.elasticsearch.v1`, `werbot.connector.mcp.v1`, and the shared types of `werbot.connector.v1`.

### Go packages

- `github.com/werbot/werbot/sdk`: the module registry and host contract: `Module`, `Host`, `GatewayHost`, `Register`, `Modules`, `RegisterUI`, `UI`, `Feature` (with its constants and `Features`), `Grant`, `Auth`, `Principal`, `AuditEvent`, `Mail`, `MailTemplate`, `Jobs`, `InsertOpts`, `Leader`, `Metrics`, `Counter`, `Gauge`, `Histogram`, and the external login contract: `AuthConnector`, `IdPRef`, `ExternalIdentity`, `ClaimMapping`, `ExternalLink`, `IdPInfo`, `RecheckResult`, `LoginResult`, `Identity`, `ErrNotSupported`, `ErrInvalidCredentials`, `ErrNotFound`, and the provisioning contract of `Identity`: `ProvisionInput`, `ReasonSCIM`, `ReasonSSF`, `ReasonIdP`, `ReasonInactive`, `ErrAlreadyExists`, `ErrInvalidArgument`, `ErrLastOwner`, and `Identity.UserByVerifiedEmail` (the enabled member of an organization with a verified email), and the approval contract: `ApprovalRule`, `ApprovalHook`, `ApprovalChannel`, `Notification`, `NotifyApproval`, `NotifyBreakGlass`, `NotifyAgentDangerous`, `NotifyDenial`, `NotifyModeration`, `Approvals`, `Approval`, `Vote`, `Evaluation`, `Subjects`, `ValidRuleName`, `VoteApprove`, `VoteDeny`, `ViaUI`, `ViaOnCall`, `ApprovalPending`, `ApprovalApproved`, `ApprovalDenied`, `ApprovalExpired`, `ErrNotEligible`, `ErrNotPending`, and the access management contract: `Access`, `AccessScope`, `AccessItem`, `ResourceSelector`, `ItemBinding`, `ItemTeamMember`, `ItemGrant`, `ItemAgentSponsorship`, `Policy`, `PolicyDraft`, `PolicyDraftCustom`, `PolicyDraftCommandRule`, `PolicyDraftMFARule`, `PolicyDraftResourceRules`, `PolicyDraftBinding`, `AccessRequest`, `OpConnect`, `OpExec`, `OpQuery`, `Decision`, `RecordedDecision`, `SimulationChange`, `Simulation`, `BecameAllowed`, `BecameDenied`, `ObligationsChanged`, `Outcome` and the `Host` methods `Access`, `Policy` and `AuditRetention` ([enterprise.md](enterprise.md#access-management-services)), and the AI assistant contract: `PolicyContext`, `PolicyContextTimeout`, `LLM`, `LLMMessage`, `LLMReply`, `ErrLLMNotConfigured`, `ErrLLMUnavailable`, `Sessions`, `SessionInfo`, `SessionEvent`, `SessionHook`, `AuditFilter`, `AuditRecord`, `CustomPolicyInput`, the `Approval` facts `Classes`, `BreakGlass`, `ResourceLabels`, `RecentDenials` and `Risk`, `Approvals.View`, `Policy.Validate`, `Policy.CreateCustom` and the `Host` methods `AddPolicyContext`, `LLM`, `Sessions`, `AddSessionHook` and `SearchAudit` ([enterprise.md](enterprise.md#ai-assistant-services)), and the audit sink contract: `AuditSinkKind` (with `Timeout`), and the module services of the gateway: `SnapshotPart`, `MaxSnapshotPart`, `SessionRequirement`, `RequirementQuery`, `Requirement`, `Credentials`, `CredentialInfo`, `ErrCredentialChanged`, `ErrInvalidCredential`, `GatewayCaller`, `CredentialIssuer`, `SessionGate`, `OutputFilter`, `SessionFilter`, `TextMasker`, the `Host` methods `AddSnapshotPart`, `SnapshotChanged`, `AddSessionRequirement`, `Credentials`, `HandleGatewayCall`, `NotifyChannels`, `AddTextMasker`, `AddKeyStore`, `KeyStoreInUse`, `AddRecordingLock` and `Recordings`, the key store contract `KeyStore` and `KeySignTimeout`, and the `GatewayHost` methods `SnapshotPart`, `OnSnapshot`, `Call`, `Report`, `AddCredentialIssuer`, `AddSessionGate`, `AddOutputFilter`, `Resource`, `Credential`, `Owner`, `DialSSH` and `DialTarget` ([gateway.md](gateway.md#enterprise-modules)). `Host.SafeHTTP` is the client for URLs that outside parties name: it refuses special-purpose addresses, except the ones the operator lists in `WERBOT_SAFEHTTP_ALLOW` ([configuration.md](configuration.md#private-addresses-for-modules)), and returns redirects as responses. Only the core implements `Host`, `GatewayHost`, `Auth`, `Identity`, `Approvals`, `Access`, `Policy`, `LLM`, `Sessions`, `Jobs`, `Leader` and `Metrics`: a minor release may add methods to them. Modules implement `ApprovalRule`, `ApprovalHook`, `ApprovalChannel`, `SnapshotPart`, `SessionRequirement`, `CredentialIssuer`, `SessionGate`, `OutputFilter`, `SessionFilter`, `TextMasker`, `KeyStore`, `PolicyContext`, `SessionHook` and `recordings.LockHook`: their method sets are frozen in v1. A module adds a `KeyStore` with `Host.AddKeyStore` only from `Init`, for a feature of its own (never nil); kinds match `^[a-z][a-z0-9_]{0,31}$`. The core calls a store only while its feature is enforced and creates keys only while it is also configurable; it signs once with a new ECDSA P-256 key and checks the signature before it uses the key. `KeySignTimeout` (5 s) bounds one `Sign`; signatures are never cached. `Host.KeyStoreInUse` reports whether a CA or OAuth signing key of the organization, current or next, lives in the kind. `Host.AddRecordingLock` works only from `Init`, never with nil: `OnFinish` locks each finished recording while the module is enforced (a recording finished while it is not stays unlocked), `Held` and `HoldWindows` are asked always, so a hold outlives the license, and an error of either keeps the data. `GatewayHost.AddOutputFilter` works only from `InitGateway`, for a feature of its own; `Host.AddTextMasker` only from `Init`, never with nil; a masker runs while its module is enforced, in module name order. A module adds an `AuditSinkKind` with `Host.AddAuditSink` only from `Init`, for a feature of its own; kinds match `^[a-z][a-z0-9_]{0,31}$`, `webhook`, `syslog` and `otlp` are the core kinds, formats are among `ocsf`, `native`, `cef` and `leef`, and `Timeout` is at most 5m30s (0 means 15 s, `MaxBatch` 0 means 500, `MaxBatchBytes` 0 means 1 MiB). `Host.IssueWorkloadJWT` returns a 5-minute ES256 JWT of the server's OAuth key (JWKS at `/oauth/keys`) with `sub` `module:<subject>` for a federated credential, from `Init` on; it refuses an empty audience, the Werbot API audience `werbot-api` and audiences equal to or under the public or web URL (`sdk: audience not allowed`), a subject outside `^[a-z0-9][a-z0-9_.:-]{0,127}$` (`sdk: invalid subject`), and answers `sdk: workload jwt not served` without the OAuth key. Relying parties must bind `sub`; the token is never a Werbot access token. A module adds an `AuthConnector` with `Host.AddAuthConnector` only from `Init`, for a feature of its own; kinds match `^[a-z][a-z0-9_]{0,31}$`, and `oidc` and `password` are reserved. A module adds an `ApprovalRule` with `Host.AddApprovalRule` only from `Init`, for a feature of its own (the rule is available while that feature is enforced); names match `^[a-z][a-z0-9_]{0,31}$`, and `core` is reserved. `Host.AddApprovalHook` works only from `Init` too; a hook runs while its module is granted. A module adds an `ApprovalChannel` with `Host.AddApprovalChannel` only from `Init`, for a feature of its own; kinds match `^[a-z]{1,16}$`, and `ui` and `oncall` are reserved. A vote through `Approvals.Decide` or `Approvals.AddVote` whose via is a channel kind counts only when every manual policy governing the approval (every step of a plan) allows chat approval (`chat_approve`); otherwise it is refused with `ErrNotEligible`. `Host.Approvals` is the core `Approvals` service; `Approvals.Decide` refuses the vote sources `ui` and `oncall`, `Approvals.AddVote` refuses `ui`. `Approval` carries `Ticket`, `Title`, `Reason`, `URL`, `PolicyIDs` and `GrantsUntil`: in `ApprovalHook.OnCreate` of an access request `PolicyIDs` lists every matching policy by name, in `Approvals.Get` the approval's policy; `Title` is set for access requests only. `Approvals.RevokeGrants` ends the live grants of an approval as the system (`access.grant.revoke` with its `reason` and `source`; a source matches `^[a-z]{1,16}$`) and returns how many it ended. An `ApprovalHook` error that is a `*connect.Error` with code `InvalidArgument`, `FailedPrecondition` or `Unavailable` reaches the client as it is; any other error or a panic is logged and answered `approval hook failed`. `Module.Feature` and `Host.Entitled` are deprecated: use `Module.Features` and `Host.License`. They keep working until a new major version. `Register` accepts only module names of at most 31 bytes matching `^[a-z](_?[a-z0-9])*$` (no double or trailing underscore, so the module queue `ee_<name>` is a valid River queue name), and `Host.Handle` accepts only patterns in the module namespaces below. Module job kinds `<module>.<name>` share River's kind namespace with the core: a kind the core already uses (such as `license.check`, `license.usage` and `notify.channel`) fails the module's `Init`.
- `github.com/werbot/werbot/sdk/audit`: the audit sink record and transport: `Record`, `SinkConfig` (with `Format`, the sink's stored format, one of the kind's formats), `RetryAfterError` (its text `sink asked to retry after <d>` is kept), `SyslogConfig`, `SendSyslog`, `HTTPClient`. `HTTPClient` and `SendSyslog` apply the sink network policy: no proxy, no unspecified, link-local or multicast address after DNS (loopback and private addresses are allowed), TLS 1.2 or later, redirects returned as responses, no keep-alive. It imports only the standard library and `github.com/google/uuid`.
- `github.com/werbot/werbot/sdk/gateway`: the session types the core hands to module hooks on a gateway: `Secret` (with `Username`; `LogValue` redacts it), `Resource` (with `Category` and `Kinds`), `User`, `Session` (with `Kind`), the session kinds `KindTerminal`, `KindExec`, `KindStream`, `KindDatagram`, the gate contract `GateControl` (only the core implements it: a minor release may add methods), `GateEvent` and its types `GateJoined`, `GateLeft`, `GatePause`, `GateResume`, `GateTerminate`, and `ClientTLS`, the database TLS settings of the connectors for a module that dials a database itself. It imports only the standard library and `github.com/google/uuid`.
- `github.com/werbot/werbot/sdk/recordings`: the recording lock contract: `LockHook` (modules implement it, frozen), `Store` (only the core implements it: a minor release may add methods), `Object`, `Recording`, `Filter`, `Window` (a zero `From` or `To` is an open bound), `LockConfig`, `ModeGovernance`, `ModeCompliance` and `ErrLockUnsupported`. It imports only the standard library and `github.com/google/uuid`.
- `github.com/werbot/werbot/sdk/sdktest`: `GatewayHost` (`NewGatewayHost`, `Snapshot`, `Report`, `Gates`, `Filters`), the fake `sdk.GatewayHost` for module tests, and `GateControl` (`NewGateControl`), the fake `gateway.GateControl` for `SessionGate` tests. Only tests import it. Like the core, its `DialSSH` signs in only to the host key pinned for the resource in `HostKeys` and refuses a resource without one (`host key not pinned`).
- `github.com/werbot/werbot/sdk/secrets`: the secret store contract (`Provider`, `Store`, `Auth`, `Ref` with `Scheme`, `VersionID` and `Pinned`, `ParseRef`, `Register`, `Lookup`, `ErrUnavailable`, `ErrNotFound`), the kind registry (`Describer`, `Material` with `MaterialJWT`, `MaterialSecret`, `MaterialSAToken`, `MaterialCert`, `LookupScheme`, `Kinds`), the optional parts of a provider (`Retryable`, `RetryHint`, `BatchFetcher`, `Result`) and of an `Auth` (`Dialer`, `WorkloadIdentity`), and `FetchTimeout`, `RefetchTimeout`. The method sets of `Provider` and `Auth` are frozen in v1: new behaviour comes as optional interfaces that a provider or the core type-asserts. A vault reference has `Scheme` "" (`vault://`); a reference of another scheme parses only when a `Describer` registered that scheme. `Register` also panics on a `Describer` with an empty scheme or an already registered scheme.
- `github.com/werbot/werbot/pkg/werbot/server`: `Run`, the `werbot-server` entry for builds that add modules (`werbot-ee`: `werbot.Main("werbot-ee", server.Run)` with blank imports of the modules). Linux and macOS only, like `werbot-server`.
- `github.com/werbot/werbot/pkg/werbot/werbottest`: the test harness of modules (`DB`, `Start`, `Run`, `Options`, `Server` with `SetLicense`, `DeleteLicense` and `RunJob`, and `ServeConnector`, which serves one stream of a connector under an output filter). Only tests import it: its test license issuer exists only in the test process.

### Configuration and CLI

- The 52 `WERBOT_*` variables of [configuration.md](configuration.md): names, meaning and defaults.
- The commands and flags of both binaries: `werbot` ([cli.md](cli.md#commands), [connect.md](connect.md)) and `werbot-server` (`server`, `gateway`, `web`, `migrate`, `healthcheck`, `version`; [configuration.md](configuration.md)). `werbot-server` is supported on Linux and macOS only; `werbot` runs on Linux, macOS and Windows.
- The `--json` output of `werbot ls`, `requests` and `status` ([cli.md](cli.md#json-output)): fields and `state` values are only added within `1.x`, so consumers must not match `state` exhaustively.
- `/etc/ssh/werbot/host.json` written by `werbot host enroll` and `werbot host renew` ([ssh-ca.md](ssh-ca.md#enroll-a-host)).

### HTTP

- `/mcp`: the remote MCP endpoint ([mcp-remote.md](mcp-remote.md)), with `/.well-known/oauth-protected-resource/mcp` and `/.well-known/oauth-protected-resource`.
- `/oauth/mcp-client`: the client metadata document of the MCP proxy ([mcp-proxy.md](mcp-proxy.md)).
- `GET /api/recordings/<session_id>.cast` and `GET /api/recordings/<session_id>.querylog`: recording replay with the header `X-Werbot-Recording-Verified`.
- `GET /api/terminal`: the web terminal WebSocket ([web-terminal.md](web-terminal.md)).
- `GET /api/sessions/{id}/moderate?ticket=<id>`: the moderator WebSocket of a moderated session ([web-terminal.md](web-terminal.md#moderation)).
- `GET /api/sso/<kind>/<idp_id>/start?next=<path>` and `GET` or `POST /api/sso/<kind>/callback`: the browser login through a module connector (`AuthConnector`; [sso.md](sso.md)). A failed login redirects to `/login?error=sso`.
- Module namespaces: Connect `/werbot.ee.v1.<Service>/` and HTTP `/api/ee/<module>/` belong to modules. The prefixes are reserved; the services and routes under them are not covered here.
- `/v1/ssh` on a gateway: the WebSocket input for `werbot connect` ([gateway.md](gateway.md#websocket-input)).

### MCP tools

The tools of `werbot mcp` and of the remote endpoint: `list_resources`, `ssh_exec`, `db_query`, `request_access`, `run_status`, `propose_plan`, with their input and output fields. Proxy tools keep the name `<resource>__<tool>` ([mcp-proxy.md](mcp-proxy.md#agents)).

### Records and events

- Query log lines: the keys and kinds of [databases.md](databases.md#query-log), including the `file` kind with `sha256` ([sftp.md](sftp.md#query-log)).
- Audit export: the `native`, `ocsf` (OCSF 1.9.0) and `cef` formats ([audit-export.md](audit-export.md#formats)) and the webhook signature ([audit-export.md](audit-export.md#webhook-signature)).

## Deprecation

1. A field, method, service or enum value to be removed gets the `deprecated` option in its `.proto` file, and the release notes mark it as deprecated. The same note marks a deprecated variable, flag, endpoint, tool, key or format.
2. It keeps working for at least two minor releases after that note.
3. Removal happens only in a new major version. For the protobuf API that is a new package, `werbot.v2`.

`make api-breaking` runs `buf breaking` with the `FILE` rules against the last `v1.*` tag reachable from `HEAD`, and against `origin/main` before the first one. CI runs it on every push to `main` and every pull request to `main`. Every package except `werbot.relay.v1` is checked: `buf.yaml` ignores only `proto/werbot/relay`.

## Version skew

- Server replicas run the same version N. The upgrade order is in [upgrading.md](upgrading.md#upgrade-a-cluster).
- A gateway runs N or N-1, the previous minor release of the server. A gateway newer than the server is not supported: upgrade the servers first.
- `werbot-server web` runs the same version as the server.
- A client of `werbot.v1` from an older `1.x` release (the `werbot` CLI, scripts, MCP clients) works with a newer server.

Security fixes go to the current and the previous minor release. `0.x` releases are not supported from `v1.0.0` on. Supported versions and how to report a vulnerability: [security.md](security.md#supported-versions).

## Not covered

These change in any release; the release notes list the changes.

- `werbot.relay.v1`: the protocol between server replicas, served only on their internal mTLS listener.
- The database schema. Use the API, not SQL; migrations run with `werbot-server migrate`.
- Go packages under `internal/`.
- Web UI routes and pages.
- Metric names and labels ([scaling.md](scaling.md)).
- Log messages and their fields.
