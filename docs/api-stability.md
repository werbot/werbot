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
| `AppService` | `app.proto` |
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
| `InstanceService` | `instance.proto` |
| `LicenseService` | `license.proto` |
| `LockService` | `lock.proto` |
| `MCPToolService` | `mcp.proto` |
| `MCPUpstreamService` | `mcp.proto` |
| `MemberService` | `member.proto` |
| `MFAService` | `mfa.proto` |
| `MFAChallengeService` | `mfa.proto` |
| `OAuthConsentService` | `oauth.proto` |
| `OrganizationService` | `organization.proto` |
| `OrgStorageService` | `organization.proto` |
| `OrgExportService` | `organization.proto` |
| `PolicyService` | `policy.proto` |
| `ResourcePresetService` | `preset.proto` |
| `ProfileService` | `profile.proto` |
| `ResourceService` | `resource.proto` |
| `SecretStoreService` | `secret_store.proto` |
| `SessionService` | `session.proto` |
| `SettingsService` | `settings.proto` |
| `SSHKeyService` | `ssh_key.proto` |
| `SupportAccessService` | `support_access.proto` |
| `SystemService` | `system.proto` |
| `TeamService` | `team.proto` |
| `UsageService` | `usage.proto` |

`AppService` opens applications (`OpenApp`) and manages the OIDC client of an application (`GetOIDCClient`, `SetOIDCClient`, `RotateOIDCSecret`, `DeleteOIDCClient`). `OpenAppToken` answers a token, its expiry and the address for a resource whose clients cannot sign in with a browser (`kubernetes`), and `OpenApp` refuses those types. `client_secret` is answered only when a client is created or its secret is rotated. `GetSAMLIdP` returns the addresses and certificates of the organization's SAML identity provider and `RotateSAMLKey` changes its signing key; neither answers a private key. `OpenConsole` signs the caller in to a cloud console: it answers the address to open, or the address and the signed SAML response that the browser posts to it.

`AuditSinkService.ListSinkKinds` lists every registered sink kind with its formats and license feature: the core kinds `webhook`, `syslog` and `otlp`, and the kinds of modules. `AuditSink.kind` matches `^[a-z][a-z0-9_]{0,31}$` and `format` is one of `ocsf`, `native`, `cef` and `leef`. A core kind uses `config`; any other kind sends `config` empty and uses `config_json`, a JSON object of at most 16384 bytes. It is compacted and stored as `jsonb`, so `List` returns the same members, but key order and whitespace may differ from the request. A sink whose kind is no longer registered is listed and can be deleted; `Create`, `Update` and `Reset` answer `unknown sink kind`, and `Test` reports it.

### gateway.v1

The tunnel between a gateway instance and the server, package `gateway.v1` (`proto/gateway/v1`): `TunnelService` and its messages. It is frozen like `werbot.v1`, so a gateway of either of the two previous minor releases keeps working ([Version skew](#version-skew)). Methods: `Connect`, `AuthenticateUser`, `StartSession`, `EndSession`, `PinHostKey`, `RenewCertificate`, `UploadRecordingChunk`, `FinishRecording`, `RequestApproval`, `GetApproval`, `RecordDenial`, `Stream`, `CreateMFAChallenge`, `VerifyMFATOTP`, `GetMFAChallenge`, `GetWriteCredential`, `GetProbeCredential`, `ReportMCPTools`, `RefreshCredential`, `SignTargetCert`, `GetSecretStoreAuth`, `IssueWorkloadJWT`, `IssueWorkloadCert`, `ModuleCall`, `RedeemAppCode`, `CheckAppSession`, `GetGatewayTLSCert`, `RevokeAppSession`.

### Resource configs

The `config` of each resource type is a message of its connector package ([connectors.md](connectors.md)): `werbot.connector.ssh.v1`, `werbot.connector.tcp.v1`, `werbot.connector.udp.v1`, `werbot.connector.telnet.v1`, `werbot.connector.postgres.v1`, `werbot.connector.mysql.v1`, `werbot.connector.redis.v1`, `werbot.connector.mongodb.v1`, `werbot.connector.elasticsearch.v1`, `werbot.connector.mcp.v1`, `werbot.connector.site.v1`, `werbot.connector.gcp_console.v1`, `werbot.connector.azure_portal.v1`, `werbot.connector.kubernetes.v1`, and the shared types of `werbot.connector.v1`.

### Go packages

The `sdk` packages are frozen for `1.x`; [sdk.md](sdk.md) lists every exported name, which interfaces only Werbot implements and the compatibility rules (`make sdk-apidiff`).

- `github.com/werbot/werbot/sdk`: the module registry, `Host`, `GatewayHost` and the module contracts; see [sdk.md](sdk.md).
- `github.com/werbot/werbot/sdk/audit`: the audit sink record and transport; see [sdk.md](sdk.md#contract-types).
- `github.com/werbot/werbot/sdk/gateway`: the session types of gateway hooks and `GateControl`; see [sdk.md](sdk.md#contract-types).
- `github.com/werbot/werbot/sdk/recordings`: the recording lock contract; see [sdk.md](sdk.md#contract-types).
- `github.com/werbot/werbot/sdk/secrets`: the secret store contract; see [sdk.md](sdk.md#contract-types).
- `github.com/werbot/werbot/sdk/sdktest`: fakes for module tests; only tests import it, and it is outside the freeze ([sdk.md](sdk.md#testing-modules)).
- `github.com/werbot/werbot/pkg/werbot/license`: the Enterprise license format (`Parse`, `Verify`, `Sign` with a `crypto.Signer`, `StateAt`, `IssuerKeys`) for license tools such as `werbot-license`; server code does not import it.
- `github.com/werbot/werbot/pkg/werbot/server`: `Run`, the `werbot-server` entry for builds that add modules (`werbot-server-ee`: `werbot.Main("werbot-server-ee", server.Run)` with blank imports of the modules). Linux and macOS only, like `werbot-server`.
- `github.com/werbot/werbot/pkg/werbot/werbottest`: the test harness of modules (`DB`, `Start`, `Run`, `Options`, `Server` with `SetLicense`, `DeleteLicense` and `RunJob`, and `ServeConnector`, which serves one stream of a connector under an output filter). Only tests import it: its test license issuer exists only in the test process. It is outside the freeze ([sdk.md](sdk.md#testing-modules)).

### Configuration and CLI

- The 54 `WERBOT_*` variables of [configuration.md](configuration.md): names, meaning and defaults.
- The commands and flags of both binaries: `werbot` ([cli.md](cli.md#commands), [connect.md](connect.md)) and `werbot-server` (`server`, `gateway`, `web`, `migrate`, `setup`, `invite-owner`, `detach-organization`, `purge-leave-storage`, `recordings verify`, `installation confirm`, `healthcheck`, `version`; [configuration.md](configuration.md)). `werbot-server` is supported on Linux and macOS only; `werbot` runs on Linux, macOS and Windows.
- The `--json` output of `werbot ls`, `requests`, `status` and `org list` ([cli.md](cli.md#json-output)): fields and `state` values are only added within `1.x`, so consumers must not match `state` exhaustively.
- The exit codes of `werbot-server migrate --check`, and the `--json` output and the exit codes of `werbot-server recordings verify` ([upgrading.md](upgrading.md#check-a-restored-database)): fields and `reason` values are only added within `1.x`.
- `/etc/ssh/werbot/host.json` written by `werbot host enroll` and `werbot host renew` ([ssh-ca.md](ssh-ca.md#enroll-a-host)).

### HTTP

- `/mcp`: the remote MCP endpoint ([mcp-remote.md](mcp-remote.md)), with `/.well-known/oauth-protected-resource/mcp` and `/.well-known/oauth-protected-resource`.
- `/oauth/mcp-client`: the client metadata document of the MCP proxy ([mcp-proxy.md](mcp-proxy.md)).
- `GET /api/recordings/<session_id>.cast` and `GET /api/recordings/<session_id>.querylog`: recording replay with the headers `X-Werbot-Recording-Verified` and `X-Werbot-Recording-End-Unknown`.
- `GET /api/exports/<export_id>`: the archive of a ready export of the organization, for an owner with a session cookie and a second factor as fresh as `StartExport` needs, else 403. Every request is checked, `HEAD` too; a download that runs goes on. `HEAD` answers with the headers alone; there are no byte ranges.
- `GET /api/terminal`: the web terminal WebSocket ([web-terminal.md](web-terminal.md)).
- `GET /api/sessions/{id}/moderate?ticket=<id>`: the moderator WebSocket of a moderated session ([web-terminal.md](web-terminal.md#moderation)).
- `GET /api/sso/<kind>/<idp_id>/start?next=<path>` and `GET` or `POST /api/sso/<kind>/callback`: the browser login through a module connector (`AuthConnector`; [sso.md](sso.md)). A failed login redirects to `/login?error=sso`.
- The response header `Werbot-Not-Delivered: gateways` of the Connect protocol: the change is stored, and gateways on other hosts get it later, because the [installation waits for its confirmation](failure-modes.md#gateways-and-sessions-while-the-installation-waits). During that time every successful change that could take an access away has it, also when it took none away. gRPC answers do not have it.
- Module namespaces: Connect `/werbot.ee.v1.<Service>/` and HTTP `/api/ee/<module>/` belong to modules. The prefixes are reserved; the services and routes under them are not covered here.
- `/v1/ssh` on a gateway: the WebSocket input for `werbot connect` ([gateway.md](gateway.md#websocket-input)).
- `GET /v1/ssh/{pool_id}` on the server: the SSH relay WebSocket, opened with a Bearer token of the CLI or an agent run ([gateway.md](gateway.md#relay)).

### MCP tools

The tools of `werbot mcp` and of the remote endpoint: `list_resources`, `ssh_exec`, `db_query`, `http_request`, `request_access`, `run_status`, `propose_plan`, with their input and output fields. Proxy tools keep the name `<resource>__<tool>` ([mcp-proxy.md](mcp-proxy.md#agents)).

### Records and events

- Query log lines: the keys and kinds of [databases.md](databases.md#query-log), including the `file` kind with `sha256` ([sftp.md](sftp.md#query-log)) and the `request` kind with its HTTP keys ([apps.md](apps.md#query-log)).
- Audit export: the `native`, `ocsf` (OCSF 1.9.0) and `cef` formats ([audit-export.md](audit-export.md#formats)) and the webhook signature ([audit-export.md](audit-export.md#webhook-signature)).

## Deprecation

1. A field, method, service or enum value to be removed gets the `deprecated` option in its `.proto` file, and the release notes mark it as deprecated. The same note marks a deprecated variable, flag, endpoint, tool, key or format.
2. It keeps working for at least two minor releases after that note.
3. Removal happens only in a new major version. For the protobuf API that is a new package, `werbot.v2`.

`make api-breaking` runs `buf breaking` with the `FILE` rules against the last `v1.*` tag reachable from `HEAD`, and against `origin/main` before the first one. CI runs it on every push to `main` and every pull request to `main`. Every package except `werbot.relay.v1` is checked: `buf.yaml` ignores only `proto/werbot/relay`.

## Version skew

- Server replicas run the same version N. The upgrade order is in [upgrading.md](upgrading.md#upgrade-a-cluster).
- A gateway runs N, N-1 or N-2: the server's minor release or one of the two before it. The server refuses an older gateway when it connects ([gateway.md](gateway.md#versions)). A gateway newer than the server is not supported: upgrade the servers first. The SSH relay needs `werbot` 1.3 or newer on the client.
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
