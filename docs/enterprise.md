# Werbot Enterprise

Werbot comes in two editions built from the same core:

- **Community**: `werbot-server` and the `werbot` client from this repository.
- **Enterprise**: `werbot-server-ee`, the Enterprise build of `werbot-server`. It is the same server with Enterprise modules compiled in, and it has the same roles: `server`, `gateway`, `web`, `migrate`, `healthcheck` and `version` ([configuration.md](configuration.md)). Like `werbot-server` it runs on Linux and macOS only. The client stays `werbot`: it is the same for both editions.

The modules need a license. Without one `werbot-server-ee` works exactly like Community. The edition is reported by `SystemService.GetFeatures`: `enterprise` when the binary has at least one module, otherwise `community`.

The customer guide to the license page is on the documentation site: [Enterprise license](https://docs.werbot.com/enterprise/license/). Modules are built on the frozen Go SDK: [sdk.md](sdk.md).

## Modules

The customer guides are on the documentation site: [Install](https://docs.werbot.com/enterprise/install/), [License](https://docs.werbot.com/enterprise/license/), [Upgrading](https://docs.werbot.com/enterprise/upgrading/), [API stability](https://docs.werbot.com/enterprise/api-stability/) and [Security](https://docs.werbot.com/enterprise/security/). Each module of `werbot-server-ee`, the license feature that grants it and its guide:

| Module | Directory | Feature | Guide |
| --- | --- | --- | --- |
| `ai` | `ee/ai` | `ai_assistant` | [AI assistant](https://docs.werbot.com/enterprise/ai/) |
| `approvals` | `ee/approvals` | `approval_chains` | [Approval chains](https://docs.werbot.com/enterprise/approval-chains/) |
| `cloud` | `ee/cloud` | `cloud` | [Plans](https://docs.werbot.com/cloud/plans/) of Werbot Cloud, which is not open yet |
| `dyncreds` | `ee/dyncreds` | `dynamic_db_users` | [Dynamic database users](https://docs.werbot.com/enterprise/dynamic-db-users/) |
| `itsm` | `ee/itsm` | `itsm` | [Ticket systems](https://docs.werbot.com/enterprise/itsm/) |
| `kms` | `ee/kms` | `kms` | [Key stores](https://docs.werbot.com/enterprise/kms/) |
| `license` | `ee/license` | — | [License](https://docs.werbot.com/enterprise/license/) |
| `links` | `ee/links` | `chatops`, `oncall`, `itsm` | [Linked accounts](https://docs.werbot.com/enterprise/chatops/#linked-accounts) |
| `moderation` | `ee/moderation` | `moderated_sessions` | [Moderated sessions](https://docs.werbot.com/enterprise/moderation/) |
| `msp` | `ee/msp` | `msp` | [MSP](https://docs.werbot.com/enterprise/msp/) |
| `pagerduty` | `ee/pagerduty` | `oncall` | [On-call](https://docs.werbot.com/enterprise/oncall/) |
| `pii` | `ee/pii` | `pii_masking` | [PII masking](https://docs.werbot.com/enterprise/pii/) |
| `reports` | `ee/reports` | `compliance_reports` | [Compliance reports](https://docs.werbot.com/enterprise/compliance-reports/) |
| `reviews` | `ee/reviews` | `access_reviews` | [Access reviews](https://docs.werbot.com/enterprise/access-reviews/) |
| `rotation` | `ee/rotation` | `rotation` | [Password rotation](https://docs.werbot.com/enterprise/rotation/) |
| `scim` | `ee/scim` | `scim` | [SCIM provisioning](https://docs.werbot.com/enterprise/scim/) |
| `secrets` | `ee/secrets` | `cloud_secrets` | [Secret stores](https://docs.werbot.com/enterprise/secrets/) |
| `siem_datadog` | `ee/siem/datadog` | `siem` | [SIEM sinks](https://docs.werbot.com/enterprise/siem/) |
| `siem_elastic` | `ee/siem/elastic` | `siem` | [SIEM sinks](https://docs.werbot.com/enterprise/siem/) |
| `siem_qradar` | `ee/siem/qradar` | `siem` | [SIEM sinks](https://docs.werbot.com/enterprise/siem/) |
| `siem_sentinel` | `ee/siem/sentinel` | `siem` | [SIEM sinks](https://docs.werbot.com/enterprise/siem/) |
| `siem_splunk` | `ee/siem/splunk` | `siem` | [SIEM sinks](https://docs.werbot.com/enterprise/siem/) |
| `simulate` | `ee/simulate` | `policy_simulation` | [Policy simulation](https://docs.werbot.com/enterprise/policy-simulation/) |
| `slack` | `ee/slack` | `chatops` | [Chat approvals](https://docs.werbot.com/enterprise/chatops/) |
| `ssf` | `ee/ssf` | `ssf` | [Shared Signals](https://docs.werbot.com/enterprise/ssf/) |
| `sso` | `ee/sso` | `saml`, `ldap` | [SAML](https://docs.werbot.com/enterprise/sso-saml/), [LDAP and Active Directory](https://docs.werbot.com/enterprise/sso-ldap/) |
| `teams` | `ee/teams` | `chatops` | [Chat approvals](https://docs.werbot.com/enterprise/chatops/) |
| `telegram` | `ee/telegram` | `chatops` | [Chat approvals](https://docs.werbot.com/enterprise/chatops/) |
| `worm` | `ee/worm` | `worm` | [Recording retention](https://docs.werbot.com/enterprise/worm/) |

The `license` module needs no feature: it makes the edition `enterprise` and adds the license page to the web UI. The license states and what an expired license still allows: [License](#license).

A module is part of the binary; nothing is loaded at run time. On every start:

1. The server applies the migrations of every module, licensed or not. Each module keeps its own version table (`goose_db_version_ee_<module>`), and its tables start with `ee_`. Moving back to Community leaves them unused. The core reads only `ee_legal_hold`, so that a held organization is not deleted and its retention [keeps what is held](organizations.md#legal-holds-after-a-move-back-to-community). One object stays active there: the `worm` module puts the trigger `ee_legal_hold_keep_session` on the core table `session`, so that deleting a user or resource keeps its sessions in the active legal holds. If you drop the `ee_` tables by hand, drop this trigger and its function first, or deleting a user or resource that has sessions fails.
2. The server initializes every module, licensed or not. The module mounts its handlers under its own namespaces: Connect `/werbot.ee.v1.<Service>/` and HTTP `/api/ee/<module>/`.
3. The server gates each module by its license grant, which the plan of an organization can narrow ([Organizations and plans](#organizations-and-plans)). While the module has no grant, its Connect handlers answer `PermissionDenied` `feature not licensed` and its HTTP handlers `403` `text/plain` `feature not licensed`, before the module sees the request. While the license lacks the feature, the module also runs no background work: no jobs, no cluster-wide singletons, no subscriptions.

When a license arrives, changes or goes, modules start or stop their background work within seconds, without a restart.

A module's periodic jobs run once when its background work starts (a restart or a new grant), then on their interval.

The `sso` module adds SAML 2.0 and LDAP/Active Directory sign-in as connectors of the core login page ([sso.md](sso.md)).

The `scim` module serves SCIM 2.0 (`/api/ee/scim/v2/`) for Entra ID and Okta provisioning, and the `ssf` module receives OpenID Shared Signals (push and poll) for CAEP and RISC events. Both disable members and revoke sessions through the core in one transaction ([sso.md](sso.md#disabling-a-member)). Only owners change SAML and LDAP providers, the SCIM token (rotate, delete) and Shared Signals streams, with a fresh second factor; admins read them. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. For these modules: `DeleteIdP`, `ScimService/DeleteToken`, `SSFService/DeleteStream` and an `UpdateSAML`/`UpdateLDAP` that only turns the provider off pass and are audited; the module checks the license itself.

The `approvals` module adds approval chains: a manual approval policy names up to 10 steps, each approved by `min_approvals` of its people, with step timeouts that expire a request and never approve it. The `pagerduty` module asks PagerDuty who is on call when a person requests access and either approves the on-call requester until the shift ends or adds the people on call as approvers. Both plug into the core approval path through approval rules and creation hooks ([jit.md](jit.md#votes-and-approval-rules)).

The `slack`, `teams` and `telegram` modules (feature `chatops`) post approvals to Slack, Microsoft Teams and Telegram with approve and deny buttons; a press is a vote of the member who linked that chat account, and only under policies with `chat_approve` ([jit.md](jit.md#chat-approvals)). The `links` module holds the account links of chat, PagerDuty, Jira and ServiceNow users and the chat settings.

The `itsm` module (feature `itsm`) connects requests to Jira and ServiceNow: an approval policy can require a ticket that the module checks when the request is created and every 5 minutes while its grants last, or have the module open a ticket for each request that waits for approval and, with `approve_by_ticket`, count the approvals in that ticket as votes ([jit.md](jit.md#request-ticket)). With the license expired, the `approvals`, `links`, `pagerduty` and `itsm` modules check the license themselves: `DeleteChain`, `DeleteChannel`, a `SetChannel` that only turns an enabled channel off, `OnCallService/SetConfig` with an empty key, `SetPolicyOnCall` without schedules, `ITSMService/SetConfig` with an empty config of a system and no secret (it deletes that system's settings) and `SetPolicyTicket` without a ticket pass and are audited; any other change is refused with `license expired`. A ticket rule cannot be turned to `require_ticket` false instead: without it the module opens a ticket for every request.

The `siem_splunk`, `siem_elastic`, `siem_sentinel`, `siem_qradar` and `siem_datadog` modules (feature `siem`) add audit export sink kinds that write to Splunk HEC, Elasticsearch, Microsoft Sentinel, IBM QRadar and Datadog; the core runs their export like any sink ([audit-export.md](audit-export.md#sink-kinds); customer guide: [SIEM sinks](https://docs.werbot.com/enterprise/siem/)).

The `secrets` module (feature `cloud_secrets`) registers the secret store kinds `aws_sm`, `gcp_sm`, `azure_kv`, `conjur`, `cyberark_ccp` and `delinea_ss` with `sdk/secrets`: a credential references them like Vault (`aws://`, `gcp://`, `azure://`, `conjur://`, `ccp://`, `delinea://`), the stores live in the core `secret_store` table and the gateway logs in with the pool's workload identity or a stored key ([gateway.md](gateway.md#workload-identity), [connectors.md](connectors.md#secret-store-references); customer guide: [Secret stores](https://docs.werbot.com/enterprise/secrets/)).

The `kms` module (feature `kms`) registers the key store kinds `aws_kms`, `gcp_kms`, `azure_kv` and `pkcs11` with `Host.AddKeyStore`: an organization keeps one store per kind in `ee_key_store`, its secret sealed, and its user, target and host CA keys, and the installation's OAuth signing key, move into a store by rotation; only the server signs with them ([ssh-ca.md](ssh-ca.md#ca-keys-in-a-key-store); customer guide: [Key stores](https://docs.werbot.com/enterprise/kms/)).

The `worm` module (feature `worm`) locks finished recordings with S3 Object Lock through the core `recording.lock` hook: a retention rule of the organization (`ee_recording_retention_rule`) picks recordings by all resources, resource IDs or labels, and the first match by priority sets `governance` or `compliance` retention on every object of the recording until the lock time plus its days; that date replaces the organization's recording retention ([audit-export.md](audit-export.md#retention)). A rule is saved only while the bucket has Object Lock ([failure-modes.md](failure-modes.md)). Legal holds (`ee_legal_hold`) name users, resources and sessions within a time window. A hold keeps their recordings, and the audit and query events of the organization in the window. Access requests and votes, agent runs and the names of deleted people are not part of it. The module keeps the sessions that holds matched, puts S3 legal holds on their objects while the bucket can lock, notes who set each one (`ee_legal_hold_object`) so that a release turns off only its own, and answers the core's hold checks of `recording.retention` and `audit.retention` with or without a license. Before the purge of a deleted organization it turns off the S3 legal holds that Werbot set and that released holds left on objects, and it reports the objects that keep a legal hold (`Host.OnOrgPurge`). With the license expired, rules may only be deleted, and legal holds may still be created and released (customer guide: [Recording retention](https://docs.werbot.com/enterprise/worm/)).

The `dyncreds` module (feature `dynamic_db_users`) gives each session of a `postgres`, `mysql` or `mongodb` resource its own database user: a credential issuer on the gateway creates `wb-<login>-<session suffix>` with the resource's admin credential ([connectors.md](connectors.md#admin-slot)) and drops or locks it when the session ends, and a sweeper on the instance that owns the resource ends the users of sessions that are gone. Its settings travel in the snapshot part `dyncreds`; sessions of enabled resources require the module and open only on instances that run it ([gateway.md](gateway.md#enterprise-modules); customer guide: [Dynamic database users](https://docs.werbot.com/enterprise/dynamic-db-users/)).

The `rotation` module (feature `rotation`) changes the primary password of a `postgres`, `mysql`, `mongodb` or `ssh` resource after its last session: the gateway asks the server for a lease and a new password (`rotation.begin`), sets it on the target with the admin credential or the account itself, checks it, sets the old one back on failure and reports the result (`rotation.result`); only then does the server store the new password. Failed rotations are retried from the snapshot part `rotation`. A session hook covers the ends the gateway could not ask a rotation for (an organization that was not active, a lost connection, a gateway that stopped): the rotation becomes due 30 seconds after the end and waits until a gateway of an active organization takes it (customer guide: [Password rotation](https://docs.werbot.com/enterprise/rotation/)).

The `moderation` module (feature `moderated_sessions`) holds a session until moderators watch it: a moderation rule names whose terminal and database sessions on which resources wait, who moderates them and how many moderators must be present. Its rules travel in the snapshot part `moderation`; its session gate on the gateway shows the wait, refuses the channels a moderator cannot watch, and starts, pauses or ends the session on the moderators' commands ([gateway.md](gateway.md#session-gates)). Moderators watch and command the session in the browser ([web-terminal.md](web-terminal.md#moderation); customer guide: [Moderated sessions](https://docs.werbot.com/enterprise/moderation/)).

The `pii` module (feature `pii_masking`) masks personal data in session output: a PII rule names whose sessions on which resources are masked, its detectors (cards, IBANs, e-mail addresses, phone numbers, US SSN, Russian INN and SNILS, and RE2 expressions of its own), its mode (`mask`, `redact` or `hash`, an HMAC with a key of the organization that a gateway gets per session through the module call `pii.hash_key`) and the columns left as they are. Its rules travel in the snapshot part `pii`, without the key; its output filter on the gateway merges the rules that cover a session and masks the session's output ([gateway.md](gateway.md#output-filters)). A session that an enabled rule covers when it starts requires the module; other sessions of the organization do not. Its text masker redacts the command text of [command explanations](llm.md#explain) with the detectors of the enabled rules. With the license expired, masking goes on and rules may only be turned off or deleted (customer guide: [PII masking](https://docs.werbot.com/enterprise/pii/)).

The `reviews` module (feature `access_reviews`) runs access review campaigns. A campaign (`ee_review_campaign`) names the kinds of rights to review in a resource and team scope (bindings, team memberships, live grants, agent sponsorships), who reviews them (resource owners by the label `owner`, team leads, chosen users, then fallback reviewers) and who signs the run off. Each run takes a snapshot of the rights through `Host.Access().Items` into `ee_review_item`. A revoke removes the right through `Host.Access().Revoke` in the same transaction as the decision. The hourly job `reviews.tick` starts due runs and settles overdue ones by keeping or revoking undecided items. While an organization is suspended or waits for its deletion, the job holds the deadlines of its open runs and starts none; after the return the runs get the time back, at least a day. The job marks each open run it serves (`checked_at`): a run without a mark for more than two hours, because the server was down or had no license, gets that time back before anything is settled, after more than 24 hours at least a day. A signed run stores the SHA-256 digest of its items, and database triggers refuse any change to a signed run or its items. An item also records how many resources outside the campaign's scope its binding or team membership reaches, since a revoke removes the whole right. With the license expired, campaigns may only be stopped (`UpdateCampaign` that sets `period_months` to 0 and changes nothing else; the module checks the license itself) or deleted; runs, decisions, overdue revokes and sign-off keep working (customer guide: [Access reviews](https://docs.werbot.com/enterprise/access-reviews/)).

The `reports` module (feature `compliance_reports`) builds SOC 2, ISO/IEC 27001:2022 and PCI DSS 4.0 reports from read-only checks over the live data. It reads the core tables in one repeatable-read, read-only transaction with a 60-second statement limit, plus `Host.Access().Items` and `Host.Limits().AuditRetention`, asked before it. It stores each report as HTML, CSV or JSON in `ee_report_run`, which a trigger keeps unchanged, for download at `/api/ee/reports/runs/<id>` (7 days, or 30 for a scheduled run). Schedules (`ee_report_schedule`) mail the link to owners and admins. A schedule of the inactive accounts report can also disable members inactive for 90 days with the reason `inactive`. Owners are never disabled, and nobody is while audit retention or the audit history is shorter than 90 days, or by a report that is more than 24 hours late. Schedules of an organization that is not active stay due and deliver once after its return. The days without a sign-in count from the later of the last sign-in and the last return from a suspension or a deletion, in the report and in the auto-disable. Evidence holds named columns only, never secrets. With the license expired, schedules may only be deleted; reports, deliveries and auto-disable keep working (customer guide: [Compliance reports](https://docs.werbot.com/enterprise/compliance-reports/)).

The `simulate` module (feature `policy_simulation`) decides recorded access again with draft policies through `Host.Policy().Simulate`. It also answers who can reach a resource now, or at a given time, through `Evaluate`, and which bindings and grants nobody used in a window. It stores nothing, changes no policy and writes no audit event; an organization may make 20 `Simulate` and `WhoCanAccess` calls an hour. Nothing in it is a setting, so it keeps working while the license is expired (customer guide: [Policy simulation](https://docs.werbot.com/enterprise/policy-simulation/)).

The `ai` module (feature `ai_assistant`) uses the organization's LLM endpoint ([llm.md](llm.md)) through the [AI assistant services](#ai-assistant-services) and never lets the LLM decide access. Its `PolicyContext` gives every new approval a deterministic `risk` (command class, production labels, working hours, recent denials, break-glass, agent; at most 100) without the LLM, for `auto_condition` in approval policies ([jit.md](jit.md#auto-approval-conditions)). Without the feature there is no `risk`, so such conditions are false and approvals stay manual. `ExplainRisk` lets the LLM raise only the score shown, stored in `ee_ai_risk`; `approval.risk` never changes. With summaries on, a session hook queues `ai.summary` two minutes after each session ends; when a summary rule (`ee_ai_summary_rule`) matches it, the job sends the session's masked structured events, never its PTY output, and stores `ee_ai_summary`. While the organization is not active the job sends nothing and looks again an hour later. `DraftPolicy` stores a checked Cedar draft (`ee_ai_policy_draft`) that only `ApplyPolicyDraft` (owner or admin, fresh second factor, once) turns into a custom policy, and `SearchAudit` runs the filter the LLM built with the caller's rights. Every LLM call is masked first (a masking error sends nothing) and paid from a daily token budget (`ee_ai_usage`, 200 000 tokens a UTC day by default, 0 turns the calls off). The daily job `ai.retention` (under the grant, expired included) deletes the rows of `ee_ai_summary` and `ee_ai_risk` older than the audit retention of their organization (`Host.Limits().AuditRetention`), the drafts of `ee_ai_policy_draft` created or last applied before it and the `ee_ai_usage` days before it. An organization whose plan cannot be read, or that waits for its deletion, is left to the next run. With no retention they are kept until the organization is deleted (`ee_ai_risk` also goes with its approval). Prompts and answers never reach the audit log, the logs or metric labels. With the license expired, summary rules cannot be created or changed and drafts cannot be applied; settings only narrow, rules can be deleted, and risk, summaries, drafts and search keep working (customer guide: [AI assistant](https://docs.werbot.com/enterprise/ai/)).

The `msp` module (feature `msp`) lets the owners and admins of a top level organization, the parent, create organizations for customers through `Host.Orgs()`, invite the first owner, set quotas and enter for a short time. An entry is a [support access](support-access.md) of the child: an owner of the child approves it, or has allowed it in advance, and it changes no setting. The module also gives a signed CSV report of the people and agents active in each child. Its only table, `ee_msp_settings`, has the key of that signature, sealed with the key of the parent. A quota is a row of the core table `org_limit`, so it goes on without the module ([msp.md](msp.md); customer guide: [MSP](https://docs.werbot.com/enterprise/msp/)).

A module masks output through the `sdk` interfaces `OutputFilter`, `SessionFilter` and `TextMasker`. On the gateway, `GatewayHost.AddOutputFilter` (from `InitGateway`, for a feature of its own) adds a filter that is asked for every session of an organization while its feature is enforced there and returns the session's `SessionFilter` or none; the session's terminal and exec output and the values of database replies pass through it before the client, the recording, observers and moderators ([gateway.md](gateway.md#output-filters)). On the server, `Host.AddTextMasker` (from `Init`) adds a masker of the text that [command explanations](llm.md#explain) send to the LLM; it runs while its module is enforced for the organization of the text.

Module paths refuse agent tokens (`not allowed for agent tokens`): agents use only the core API ([agents.md](agents.md)). A user who must enroll a second factor gets `mfa enrollment required` there, as on the core API ([mfa.md](mfa.md)).

### Access management services

Access reviews, compliance reports and policy simulation use three core services of `sdk.Host` ([sdk.md](sdk.md#host-services)):

- `Host.Access()` lists the rights of an organization (`Items`: bindings, team memberships, live grants and agent sponsorships within an `AccessScope`, read as one consistent snapshot) and revokes one in the module's transaction (`Revoke`): the core service of the kind audits it (`access.binding.delete`, `access.grant.revoke`, `team.member_remove`, `agent.update` with status `frozen`, which also revokes the agent's profiles) with `data.reason`, by the acting user or by the system.
- `Host.Policy()` evaluates access requests (`Evaluate`, at most 200 000) against the live policy with up to 20 drafts applied in memory: custom policies, command rules, MFA rules, resource rules and bindings, each given as the protojson of its create request and checked as that request is (`internal/policy/draft.go`). A draft is never stored, and evaluation writes nothing. `Simulate` decides again the decisions recorded in a window of at most 90 days (allowed sessions, policy denials and queries; at most 40 000 per source, the newest) without and with the drafts. It counts the records whose outcome became allowed, became denied or changed its obligations, with the 20 newest examples of each. SFTP sessions are counted as skipped (`internal/modules/policy.go`). `Schema` is the Cedar schema of custom policies.
- `Host.Limits().AuditRetention` is how long the organization keeps audit events, by `WERBOT_AUDIT_RETENTION` and its plan: 0 is forever, and an error means that it is not known now.

`Identity.Deprovision` and `Identity.RevokeSessions` also accept the reason `inactive` (`sdk.ReasonInactive`) for members without activity for 90 days; the members page shows `Disabled by inactive`.

### AI assistant services

The AI assistant uses these core services of `sdk.Host` ([sdk.md](sdk.md#host-services)). Only licensed module code calls them; the core never lets an LLM decide access.

- `Host.AddPolicyContext(p)` (from `Init`, for a feature of its own) adds a provider of auto-approval condition attributes (`risk`, 0–100). The core calls each provider enforced for the organization once per new approval, in registration order, outside any transaction, within `PolicyContextTimeout` (2 s); an error, a panic or the timeout drops its attributes and counts in `werbot_policy_context_errors_total{provider}`. Only `risk` is taken, a key two providers give is dropped, and a missing attribute makes a condition false ([jit.md](jit.md)). Providers run after the request's input is checked, so a request that policy matching refuses later still costs one call (`internal/access/policycontext.go`). `Approval` carries the facts `Classes`, `BreakGlass`, `ResourceLabels`, `RecentDenials` and `Risk` (nil when no provider gave one); the stored risk never changes after creation. `Approvals.View` returns an approval the caller may see and whether the caller may decide it, else `ErrNotFound`.
- `Host.LLM()` is the organization's LLM endpoint ([llm.md](llm.md)): `Chat` returns the answer with its model and token counts (`ErrLLMNotConfigured`, `ErrLLMUnavailable`; errors never carry the response body), `Mask` masks resource secrets, the masking patterns and the modules' `TextMasker`s, and `ApprovalText` is the escaped command text of an approval.
- `Host.AddSessionHook(h)` (from `Init`) tells `h` about every session the core closes: the first close by the gateway, a session the gateway no longer reports and a session of a lost gateway (`internal/session/service.go`). It runs while `h.Feature()` is enforced for the organization of the session, an expired license included, in a savepoint of the closing transaction; an error or a panic rolls back only its own writes and is logged as `session hook failed` with the feature. Every query of a hook filters by the session's organization. `Host.Sessions()` reads a session (`Get`) and its structured events (`Events`): the command, the query log events and the audit events that target the session, at most 5000, the first and the last half when there are more (`internal/session/events.go`).
- `Host.SearchAudit(ctx, f)` lists at most 50 audit events of the caller's organization, newest first, without their data, with the caller's rights: owners and admins only, never an agent token (`internal/modules/auditsearch.go`). `AuditFilter.Actor` matches a member of the organization by login or email.
- `Policy.Validate` checks a custom Cedar policy as the API does; `Policy.CreateCustom` creates one in the module's transaction as the caller, an owner or admin with a fresh second factor (`internal/modules/policy.go`). `CustomPolicyInput.AuditData` joins the `custom_policy.create` audit event; the core keys `name` and `enabled` win.

### Modules built for the deprecated `Feature` field

The `sdk` field `Module.Feature` and the method `Host.Entitled` are deprecated in favour of `Module.Features` and `Host.License` ([sdk.md](sdk.md#compatibility)). They keep working: a non-empty `Feature` joins the module's features, and `Entitled(f)` reports whether the license enforces `f`.

One behaviour changed. Before, the server skipped `Init` of a module that was not licensed. Now every registered module runs `Init`, and the host wrapper closes its handlers, subscriptions and background work until the license grants it. A module that guarded its own code with `Entitled` inside `Init` still works, but it no longer needs to.

## License

A license is a signed token issued for one installation. It names the customer, the expiry date, the licensed features and the limits. Werbot checks the signature offline: it never calls the vendor.

### Installation ID

Each installation has an ID, created once when the database is first set up. A license is issued for this ID, and a license for another installation is refused with `license: wrong installation`. An instance admin finds the ID on the license page of the Enterprise web UI (**Instance, License**) and in the answer of `LicenseService.GetLicense`.

The ID lives in the database. A restored backup or a copy of the database has the same ID and accepts the same license. Use a copy only as a replacement of the installation, not as a second one: a server on a copy [waits](failure-modes.md#a-restored-backup-and-a-copy-of-the-database) until an operator confirms that it is the installation.

### Upload and delete

Only [instance admins](organizations.md#instance-admins) read, upload and delete the license; `LicenseService` refuses everybody else with `instance admin required` (`internal/system/rpc_license.go`), and `GetLicense` always answers `can_manage` true. Upload and delete need a fresh second factor when the instance admin has one or their organization requires one ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)). `SetLicense` refuses a token with `InvalidArgument`:

| Message | Cause |
| --- | --- |
| `license: malformed` | Not a license token: wrong format, an unknown field or version. |
| `license: unknown key` | Signed with a key this release does not know. |
| `license: bad signature` | The signature does not match the content. |
| `license: wrong installation` | Issued for another installation ID. |
| `license: expired` | The expiry date has passed. |

The server stores the token in the database. No API answer returns the token or its signature.

Deleting the license sets the state to `none`: every module stops within seconds. The web UI asks for confirmation first.

Every replica picks up a change within seconds. A replica also rereads the license every hour and after its `LISTEN` connection to PostgreSQL reconnects. A gateway gets with its policy snapshot the grants of its pool's organization: the license's, narrowed by the organization's plan. A gateway that has no snapshot yet has no grants.

### States

| State | When | Modules | Module settings |
| --- | --- | --- | --- |
| `none` | No license, or one that no longer verifies. | Stopped. | Refused (`feature not licensed`). |
| `valid` | More than 30 days before the expiry date. | Work. | Change. |
| `warning` | Within 30 days before the expiry date. | Work. | Change. |
| `grace` | Within 14 days after the expiry date. | Work. | Change. |
| `expired` | 14 days or more after the expiry date. | Work as configured. | Frozen. |

The grant of a feature has two parts. **Enforce**: the feature is in the license and the state is not `none`; the module's protections and background work run. **Configure**: Enforce, and the state is not `expired`; the module's settings may change.

After the grace period the settings freeze: a module method that changes settings answers `FailedPrecondition` `license expired`. Everything already configured keeps working: protections, sign-in through the module, exports. An audit sink of a module kind may still be disabled or deleted ([audit-export.md](audit-export.md#sink-kinds)), dynamic database users and password rotation may still be turned off for a resource, moderation rules may still be deleted, PII rules may still be turned off or deleted, and key stores may still be tested and deleted. Retention rules may still be deleted, legal holds may still be created and released, and an MSP may still remove a quota. Upload a new license to unfreeze.

A daily job (`license.check`) records the state. Each change writes the audit event `license.state` in every organization. The instance admins who can sign in get an email when the state becomes `warning`, `grace` or `expired`, and again every 7 days in `warning` and `grace`; without such an instance admin the owners of every organization get it. The web UI shows a banner: instance admins see the dates, other owners and admins see the state without a date, members see none.

### Usage and limits

A license may limit active users and active agents (`0` means no limit). A daily job (`license.usage`) counts those active on the last 30 UTC days, today included, each once across organizations:

- an **active user** is a person with an audited action of their own in an organization they are a member of;
- an **active agent** had a run start or an audited action of a run.

The rules are the same as for the usage page ([usage.md](usage.md#who-is-active)).

Usage over a limit never blocks anyone. The same recipients get an email at most once every 7 days, and instance admins see a banner.

### Audit

| Event | When |
| --- | --- |
| `license.set` | An instance admin uploads a license. |
| `license.delete` | An instance admin deletes the license. |
| `license.state` | The state changes (`data`: `from`, `to`, `license_id`), written by the system in every organization. |

`license.set` and `license.delete` are events of the installation: they appear in no organization's audit log and no audit sink exports them. Instance admins read them on **Instance, Audit log** (`InstanceService/ListInstanceAudit`, [organizations.md](organizations.md#audit)).

## Organizations and plans

A module function works for an organization when the license has it and the organization's plan has it. Plans come from a module that calls `Host.AddOrgPlans` ([sdk.md](sdk.md#organizations-grants-plans-limits)). In `werbot-server-ee` that is the module `cloud`, and its plans apply only with the feature `cloud` in the license. The license of a self-hosted installation does not have it, so every organization there has every licensed function and no plan limits ([usage.md](usage.md)).

Where plans apply:

- The server checks the organization of the work: the caller of a module page or API, or the organization of the approval, session, sign-in, sink, store or recording. A public endpoint (SCIM, Shared Signals, webhooks) checks it once it knows the organization. A gateway follows the grants of its pool's organization.
- A job of an organization without the function waits and is tried again every hour, except the one that takes the S3 legal hold of a released hold off the objects and the one that repairs such a lock when a request to take it off got no answer. Periodic jobs, leaders and subscriptions of a module start and stop with the license, and their work leaves out an organization without the function: no connection to Slack or to a polled Telegram bot, no Shared Signals poll, no ticket check, no access review or scheduled report, no SAML metadata fetch. Clean-up jobs run for every organization.
- What the function has left can be seen and removed, but not changed or turned off (`feature not licensed`), unlike after a license expired: identity providers, account links, the SCIM token, Shared Signals streams, chat channels, approval chains, PagerDuty and ticket system settings, moderation, PII, retention and AI summary rules, legal holds, report schedules, review campaigns without runs, key stores without keys in use, the [quotas](msp.md#remove-a-quota) of an MSP, SIEM sinks and cloud secret stores that no credential refers to. Who may remove and the recent second factor stay as before, and every removal is audited. What was removed does not come back with the function. Five settings cannot be removed or turned off until it returns: the on-call mode and the ticket rule of an approval policy, dynamic database users, password rotation and the switches of the AI assistant. An approval policy can always be reset from a module rule to the core rule ([jit.md](jit.md#votes-and-approval-rules)).
- A **frozen** plan freezes the settings of the core and of the modules (`organization frozen`; the few module methods that may still narrow a setting answer `license expired` to any other change). Some of these settings protect something, for example an approval chain or a masking rule: they can be removed or switched off, and not put back before the plan is active ([the list](failure-modes.md#a-frozen-plan)). What is configured keeps running, and reading, access and exports go on; taking access away and deleting the organization work too ([failure-modes.md](failure-modes.md#a-frozen-plan)). A plan that the server cannot read and never saw freezes the module settings alone (`license expired`). Two checks wait until it is read: scheduled compliance reports, which can disable inactive members, stay due, and access reviews settle no overdue run and start none.
- A SAML or LDAP sign-in of an organization without the function is refused before the identity provider or the directory is asked, so no password is sent there.
- An organization that loses `kms` can no longer sign SSH certificates with a key in such a store, as after a lost license.
- An organization whose only providers need `saml` or `ldap` loses sign-in through them together with these features. Where it requires single sign-on, only owners who have a password get in. An account that an identity provider created has no Werbot password and cannot set one, and a password reset sends it nothing. Before a plan or license change takes the last provider, make sure that an owner has a password; turning the requirement off does not help an owner without one. If no owner has a password, an owner who is still signed in invites somebody who has no account yet as owner, who sets a password when accepting (that account takes a place under `active_humans`), or makes a member with a password an owner. Do this while the plan is active: a frozen plan refuses new invitations and role changes. An owner with a password can turn the requirement off ([sso.md](sso.md#requiring-sso)). When no owner can sign in any more, whoever runs the server [invites a new owner](organizations.md#invite-an-owner-on-the-server).

What each area does while a function is missing, and what is caught up when it returns: [failure-modes.md](failure-modes.md#a-function-leaves-a-plan-and-comes-back).

### Suspended and deleted organizations

An organization that is suspended or waits for its deletion can only be read, and this holds for the modules too: a module method whose name starts with `Get` or `List` works, any other answers `organization suspended` or `organization pending deletion`, also `SearchAudit`, a simulation, a test of settings or a decision in an access review. The addresses of modules under `/api/ee/` are closed to a signed-in user as a whole, so a stored compliance report cannot be downloaded there; an export of the organization has its data. The state and the plan of the caller's organization do not close two services of the module `cloud`: `SignupService`, for the sign-up to Werbot Cloud, and `CloudOperatorService`, for its instance admins. What each state allows: [failure-modes.md](failure-modes.md#an-organization-that-is-not-active).

A blocked organization cannot be read either: every method of a module answers `organization blocked`, except those two services and the billing portal for an owner. While an organization is blocked SCIM answers every request `403` `organization is not active`, also a reading one, so a person whom the directory deactivates meanwhile stays enabled. After the return start a full synchronization in the directory and compare the members.

## Mixed gateway pools

Run one edition per gateway pool. Modules that work on the gateway run only in `werbot-server-ee gateway`. Each gateway instance reports the modules it initialized in its heartbeat, and the Gateways page shows them per instance.

When the online instances of a pool report different module sets, for example some run `werbot-server gateway` and some `werbot-server-ee gateway`, the pool is **degraded**: the Gateways page shows a badge and the API sets `Gateway.degraded` ([gateway.md](gateway.md#several-instances)). Replace or upgrade the odd instances. A session that requires a module opens only on an instance that runs it ([gateway.md](gateway.md#enterprise-modules)): any other instance refuses it and does not move it to another instance. The Linux packages and `install.sh` hold the Community gateway, so a pool with Enterprise modules starts its instances with Docker or Helm and the image `ghcr.io/werbot/werbot-ee` ([gateway-install.md](gateway-install.md#docker)).

## Command explanations

Explaining command and plan approvals through an LLM is part of both editions and needs no license: [llm.md](llm.md).

## Roadmap

- Multi-region: not planned.
- Several organizations in one installation: available ([organizations.md](organizations.md)). Organizations under a parent organization: available with the module `msp` ([msp.md](msp.md)). There is one level, and a child cannot be moved to another parent. Whoever runs the server can [detach it](msp.md#detach-a-child).
