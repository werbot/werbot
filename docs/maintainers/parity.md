# Parity

Every parity item of the phase 2 and phase 3 designs has a test or a Playwright spec that proves it; the two phase 3 items that are not built in Community link the page that says so.
`go test ./test/parity/` checks that each name below exists, that each linked doc anchor exists, and that the tables have 25, 9, 27 and 11 rows.

Red-team tests (`test/redteam`), cluster scenarios (`test/cluster`), `TestSSHD` (`test/sshd`), the Kubernetes tests on a kind cluster (`make e2e-kind`, `make redteam-kube`) and Playwright specs run on a stand. The other tests run in `make test`.

## Parity

| # | Item | Proof |
| --- | --- | --- |
| 1 | Role and resource request with a reason | `TestCreateRequestReasonAndDuration`, `web/e2e/requests.spec.ts`; [access requests](../jit.md#access-requests) |
| 2 | Approval rules | `TestSelfApprovalForbidden`, `TestFourEyesExcludesSponsor`; [approval policies](../jit.md#approval-policies) |
| 3 | Approval timeout is a denial | `TestRedteamApprovalTimeoutDenies`, `TestRedteamApprovalDecidedAfterTimeout` |
| 4 | Duration ceilings | `TestGrantDuration`, `TestExpire`; [organization settings](../jit.md#organization-settings) |
| 5 | Auto-approval, manual approval wins | `TestAutoBlockedByManual` |
| 6 | Session ends on grant expiry and revoke | `TestRedteamGrantExpiryBreaksSession`, `TestRedteamGrantRevokeBreaksSession`, `TestScenario18GrantExpiresWhileReplicaIsKilled`; [ending sessions](../jit.md#ending-sessions) |
| 7 | Break-glass with recording | `TestBreakGlass`, `TestE2EBreakGlassIsRecorded`; [break-glass](../jit.md#break-glass) |
| 8 | Per-session MFA, WebAuthn, window, session binding | `TestE2EChallengeOfOtherUserRejected`, `TestE2EMFAReuseWithinWindow`, `web/redteam/sso.redteam.ts` |
| 9 | MFA with plain `ssh` | `TestE2ESSHMFAApprovePage`, `TestE2ESSHMFATOTP`, `TestE2EOpenSSHClientMFA`; [SSH](../mfa.md#ssh) |
| 10 | MFA on admin actions | `TestRequireFreshMFA`, `web/redteam/sso.redteam.ts`; [fresh MFA](../mfa.md#fresh-mfa-for-admin-actions) |
| 11 | OIDC with claims mapping and PKCE | `TestApplyMapping`, `web/redteam/sso.redteam.ts`; [claims mapping](../sso.md#claims-mapping) |
| 12 | CLI login: loopback and device flow | `TestLoginLoopback`, `TestLoginDevice`, `TestScenario20CLILoginThroughSeparateWeb`; [log in](../cli.md#log-in) |
| 13 | CLI session TTL in settings | `TestRefreshSlidingTTL`, `TestRefreshAfterMaxLowered` |
| 14 | Live view | `TestScenario15LiveViewAcrossReplicas`, `TestE2ELiveObserve`; [live view](../web-terminal.md#live-view) |
| 15 | Join as observer | `TestObserveIgnoresInput`, `TestLiveDropsBrowserInput` |
| 16 | Terminate in 5 s or less | `TestScenario16TerminateFromOtherReplica` (2 s or less); [terminate](../web-terminal.md#terminate) |
| 17 | Locks | `TestRedteamKillSwitchTargets`, `TestStrictPolicyStale`; [locks](../jit.md#locks) |
| 18 | Recording fails closed | `TestSpoolCapTerminatesRecorder` |
| 19 | Web terminal with recording | `TestScenario15WebTerminalAcrossReplicas`, `web/e2e/terminal.spec.ts` |
| 20 | Re-evaluation in 5 s or less | `TestRedteamGrantRevokeBreaksSession` (2 s or less), `TestRedteamFrozenAgentLosesTokenAndSession` |
| 21 | Obligations | `TestApprovalObligation` and `TestRedteamApprovalGrantedRunsCommand` (`approval`), `TestRedteamSecretNotVisibleToAgent` (`mask`), `TestE2ESSHMFAApprovePage` (`mfa`), `TestE2EExecDeniedWithMessage` (`@message`); [command approvals](../policies.md#command-approvals), [output masking](../policies.md#output-masking) |
| 22 | MCP RBAC per tool | `TestAgentBaselineReadOnlyExactSet`, `TestRedteamPromptInjection`; [Werbot MCP](../agents.md) |
| 23 | MCP audit with arguments | `TestRedteamDenialHasAuditTrail`; [run timeline](../agents.md#run-timeline) |
| 24 | MCP `ssh_exec` with timeout and output limit | `TestSSHExecTimeout`, `TestSSHExecTruncates`; [limits](../agents.md#limits) |
| 25 | Agent kill switch | `TestRedteamFrozenAgentLosesTokenAndSession`; [kill switch](../agents.md#kill-switch) |

## Failure matrix

The nine rows of the phase 2 failure matrix. The user-facing table is in [failure modes](../failure-modes.md).

| Failure | Test |
| --- | --- |
| Server unavailable while a request waits for approval | `TestRedteamApprovalDecidedAfterTimeout`, `TestApprovalServerDownTimesOut` |
| Replica dies under a web terminal or live view | `TestScenario15KillBridgeReplica` |
| `NOTIFY` lost | `TestResendDecisionsOnConnect`, `TestTerminateResentOnResync` |
| Internal listener unreachable | `TestScenario15RelayUnavailableWhenInternalListenerDown` |
| Authorization server unavailable | `TestSignerKeepsValidCertWhenRenewFails` |
| Client clock skew | `TestSignerClockSkew` |
| `lock_mode = strict` without a tunnel | `TestStrictPolicyStale` |
| Identity provider unavailable | `TestOIDCIdPDownRefusesLogin`, `TestRecheckKeepsSessionsWhenIdPDown` |
| MFA confirmation did not arrive | `TestMFATimeout`, `TestE2EMFATimeout` |

## Phase 3 parity

| # | Item | Proof |
| --- | --- | --- |
| 1 | PostgreSQL, MySQL, Redis, MongoDB and Elasticsearch through the proxy with credential injection | `TestPostgresThroughGateway`, `TestMySQLThroughPipeline`, `TestRedisClientsIntegration`, `TestMongoClientsIntegration`, `TestESClientsIntegration` |
| 2 | Audit of every query with its parameters | `TestQuerylogIntegrity`, `TestPgxExtendedLoggedOnce`, `TestQuerylogIngest` |
| 3 | Query replay for every protocol | `TestReplayQuerylog` (one server replay path for the query log of every protocol); query log lines: `TestQuerylogIntegrity` (PostgreSQL), `TestQueryAllowed` (MySQL), `TestRedisJournal`, `TestMongoJournal`, `TestESJournal`, `TestToolCallLog` (MCP) |
| 4 | Policy on every query with blocking | `TestPhase3HumanQueryRule`, `TestQueryDeniedERR1227`, `TestRedisPipelineDenialOrder`, `TestMongoDeniedReply`, `TestESDenied403`, `TestRedteam7InjectedOperationsDenied` |
| 5 | Table and write table context (`tables`, `write_tables`) | `TestQueryContextInPolicy`, `TestTablesSortedUnique` |
| 6 | Approval of a single query | `TestApproveHoldFlow`, `TestRerunApprovalApproved`, `TestRedisApprovalRerun`, `TestRedteam7UpdateInProdWaitsForApproval`, `TestQueryApprovalAcrossReplicas` |
| 7 | Agent read-only at the database level with a checked credential | `TestReadonlyCheckerFindsWrite`, `TestAgentClassifierFailureStillReadOnly`, `TestCheckGrants`, `TestAgentWriteBlockedByGrantsWhenClassifierLies`, `TestRedisReadonlyCheck`, `TestMongoReadonlyCheck`, `TestESReadonlyCheck`, `TestRedteam8ClassifierFailureStillReadOnly` |
| 8 | Row and byte limits for agents | `TestRowLimit`, `TestByteLimitCatchesAggregatedCell`, `TestAgentRowLimit`, `TestRedisAgentResultLimit` |
| 9 | Result masking for agents | `TestMaskDataRowForAgent`, `TestAgentMasking`, `TestAgentResultMaskedAndTruncated` |
| 10 | Query cancel | `TestCancelLongQuery`, `TestKillQueryThroughGateway` |
| 11 | Redis RESP3 and pub/sub | `TestCopyReplyRESP3`, `TestRedisClientsIntegration` |
| 12 | MongoDB with compression and replica set | `TestMongoCompressedChecked`, `TestMongoPrimaryRedirectOnlyWithinHosts` |
| 13 | `db_query` for agents | `TestPhase3AgentSelect`, `TestMySQLQueryOK`, `TestDBQueryRedis`, `TestDBQueryUsesWarmPool` |
| 14 | Remote MCP with OAuth 2.1 (RFC 9728, RFC 8707, client metadata document) | `TestE2ERemoteMCPFlow`, `TestUnauthorizedHasResourceMetadata`, `TestScenario21RemoteMCPAcrossReplicas` |
| 15 | Agent plan approval | `TestPlanStepMatch`, `TestRedteam9PlanApprovalDoesNotLiftDeny`, `TestScenario24PlanApprovalAcrossReplicas` |
| 16 | MCP proxy: rules per tool, list filter and call check | `TestToolsListHidesDenied`, `TestMCPProxyGlobDeny`, `TestRedteam10HiddenToolDenied` |
| 17 | Policy on tool arguments | `TestCustomArgsPolicy`, `TestArgsToCedar` |
| 18 | Tool substitution protection | `TestSchemaChangeBlocksTool`, `TestRedteam10ToolRugPullBlocked` |
| 19 | OAuth to the upstream per user, the client token never forwarded | `TestMCPProxyOAuth`, `TestRedteam10ClientTokenNotForwarded` |
| 20 | Separate target CA, a certificate per connection with one login | `TestSignTargetCert`, `TestRedteam11UserCertRejectedByHost`, `TestScenario23SignTargetCertViaOtherReplica` |
| 21 | Host certificates with a lifetime and auto-renewal, rotation without manual steps | `TestRenew`, `TestE2ERotation`, `TestSSHD`, `TestRedteam11HostWithoutPasswords`, `TestRedteam11BareHostKeyRejected` (a bare host key ends the session with an error before any login), `TestRedteam11RevokedHostRejected` |
| 22 | Audit export without loss | `TestReadReverseCommitOrder`, `TestAuditExportSurvivesServerRestart`, `TestRedteam12ServerKilledDuringExport`, `TestScenario22SingleSinkExecutor` |
| 23 | OCSF | `TestOCSFRequiredBySchema`, `TestOCSFGolden` |
| 24 | Webhook signature, syslog over TLS | `TestWebhookSignatureVector`, `TestSyslogTLS`, `TestAuditExportCollectorAndSyslog` |
| 25 | Vault and OpenBao in Community, login without static secrets | `TestE2EVaultJWTPasswordSSH`, `TestIntegrationAuthMethods`, `TestRedteam13VaultSecretNotLeaked` |
| 26 | Cloud secret managers, CyberArk, dynamic credentials: Enterprise | `TestRegister` (the `sdk/secrets.Register` extension point); [Enterprise](../vault.md#enterprise) |
| 27 | Web SQL console: not built (decision 7) | [not in scope](../databases.md#not-in-scope) |

## Phase 3 failure matrix

The eleven rows of the phase 3 failure matrix. The user-facing table is in [failure modes](../failure-modes.md).

| Failure | Test |
| --- | --- |
| Server unavailable during database sessions | `TestDBSessionsSurviveServerOutage` |
| MySQL session with an `sql_mode` or character set the classifier does not follow | `TestUnsafeLexingSessionIsOpaque`, `TestUnsafeLexingWithAllowedDatabasesRefused` |
| Parser panic or timeout | `TestClassifyPanicIsOpaque`, `TestPoolBusyIsOpaque`, `TestBrokenParserFailsClosed` |
| Parser still warming up or warm-up failed | `TestClassifyBeforeWarmupIsTransientOpaque`, `TestWarmupErrorRefusesAll` |
| Database unavailable | `TestServeDialsThroughSession` (PostgreSQL `08006`), `TestHandshakeDBUnavailable`, `TestMongoUpstreamFailure` |
| `agent_readonly` credential failed the check | `TestPhase3AgentWithoutVerifiedCredential`, `TestRedteam8AgentCredentialWithWriteClosesResource` (`has_write` within 120 s: one health pass and a heartbeat) |
| Vault unavailable | `TestE2EVaultDownNewSessionDenied`, `TestScenarioVaultDownActiveSessionsLive` |
| Audit sink unavailable | `TestRunFailureKeepsCursor`, `TestScheduleAlertsAfterHour` |
| Host certificate renewal fails | `TestNotifyExpiring`, `TestRenewRollback` |
| MCP upstream unavailable | `TestUpstreamDownToolIsError` |
| Client metadata document unavailable | `TestCIMDTokenWithoutDocument` |

## Kubernetes parity

The rows keep the numbers of the parity list for web applications and clusters. Row 21 (policy per API request) is not built.

| # | Item | Proof |
| --- | --- | --- |
| 15 | Cluster credentials: the pod's service account or a kubeconfig, with a warning for a token that never expires | `TestNewClusterInCluster`, `TestNewClusterKubeconfig`, `TestInClusterTokenRotation`, `TestInClusterRefusedOnEmbedded`, `TestCheckLegacyToken`; [modes](../kubernetes.md#modes) |
| 16 | Impersonation of the user, with client headers removed and `system:` groups refused | `TestIdentityHeaders`, `TestStripClientImpersonation`, `TestIdentitySystemGroupRejected`, `TestKubeClientImpersonationIgnored`, `TestKubeE2ENativeAudit`; [RBAC](../kubernetes.md#rbac) |
| 17 | Rights of the gateway's account, checked and constrained from 1.36 | `TestCheckConstrainedRBAC`, `TestCheckLegacyRBAC`, `TestCheckExcessRights`, `TestCheckMatchesChartRules`, `TestKubeE2EChartRBAC`; [resource check](../kubernetes.md#resource-check) |
| 18 | Streaming over WebSocket and SPDY, resize, unbuffered watch | `TestExecWebSocketV5`, `TestExecSPDY`, `TestPortForward`, `TestWatchStreamsUnbuffered`, `TestKubeE2EKubectlMatrix`, `TestKubeE2ETTYExec`; [commands](../kubernetes-sessions.md#commands) |
| 19 | Every command recorded, a copy hashed | `TestKubeExecRecorded`, `TestKubeExecAlwaysRecorded`, `TestFileTransferHashed`; [copies](../kubernetes-sessions.md#copies) |
| 20 | API journal with request bodies and no Secret | `TestProxyQuerylog`, `TestSecretBodiesNeverLogged`, `TestKubeSecretBodiesNotInQuerylog`; [journal](../kubernetes-sessions.md#journal) |
| 22 | Client: `werbot kube login` with an exec plugin and `werbot connect --exec` | `TestKubeLoginWritesContext`, `TestKubeCredentialsOutput`, `TestConnectKubernetesExec`, `TestKubeE2EKubectlMatrix`; [sign in](../kubernetes.md#sign-in-with-kubectl) |
