---
title: API stability
sidebar:
  badge:
    text: Enterprise
---

The Enterprise API follows the rules of the core API ([API stability](/api-stability/)): within `1.x` a release may add to the surface below, but it does not remove, rename or change the meaning of anything in it. Clients ignore what they do not know: unknown fields, enum values and JSON keys.

## werbot.ee.v1

The services of the Enterprise modules, package `werbot.ee.v1`, served by `werbot-server-ee` over Connect, gRPC and gRPC-Web at `/werbot.ee.v1.<Service>/<Method>` on the server's HTTP address. Every service, method, message, field and enum value of the package is covered.

| Service | File | Module |
| --- | --- | --- |
| `AccessReviewService` | `reviews.proto` | `reviews` |
| `AccountLinkService` | `links.proto` | `links` |
| `AIService` | `ai.proto` | `ai` |
| `ApprovalChainService` | `approvals.proto` | `approvals` |
| `ChannelService` | `channel.proto` | `links` |
| `CloudOperatorService` | `cloud.proto` | `cloud` |
| `CloudService` | `cloud.proto` | `cloud` |
| `ComplianceReportService` | `reports.proto` | `reports` |
| `DynamicUsersService` | `dyncreds.proto` | `dyncreds` |
| `EnterpriseIdPService` | `idp.proto` | `sso` |
| `ITSMService` | `itsm.proto` | `itsm` |
| `KeyStoreService` | `kms.proto` | `kms` |
| `LegalHoldService` | `worm.proto` | `worm` |
| `ModerationService` | `moderation.proto` | `moderation` |
| `MSPService` | `msp.proto` | `msp` |
| `OnCallService` | `oncall.proto` | `pagerduty` |
| `PIIService` | `pii.proto` | `pii` |
| `PolicySimulationService` | `simulate.proto` | `simulate` |
| `RetentionService` | `worm.proto` | `worm` |
| `RotationService` | `rotation.proto` | `rotation` |
| `ScimService` | `scim.proto` | `scim` |
| `SignupService` | `cloud.proto` | `cloud` |
| `SSFService` | `ssf.proto` | `ssf` |

The services of the module `cloud` are for Werbot Cloud, which is not open yet: they can still change.

The license and the edition are core services: `LicenseService` (instance admins only) and `SystemService.GetFeatures` of `werbot.v1`.

Before a module sees a call, the server checks it in this order:

1. Without a grant of the module's feature the call answers `PermissionDenied` `feature not licensed`.
2. An agent token is refused with `not allowed for agent tokens`, and a user who must enroll a second factor first gets `mfa enrollment required`.
3. A method with the option `(werbot.ee.v1.mutating) = true` changes module settings. While the license is `expired` the server answers it with `FailedPrecondition` `license expired`.

Methods that may only narrow settings, such as a delete or a turn-off, are not mutating: the module checks the license itself and refuses any other change with the same `license expired`. Each module page names them; the license rule: [Frozen settings](/enterprise/license/#frozen-settings).

## HTTP

Paths under `/api/ee/` that providers and browsers call. Each answers `403` `text/plain` `feature not licensed` while its module has no grant.

| Path | Method | Used by |
| --- | --- | --- |
| `/api/ee/scim/v2/…` (`Users`, `Groups`, `ServiceProviderConfig`, `ResourceTypes`, `Schemas`) | SCIM 2.0 | The identity provider, with the SCIM token ([SCIM provisioning](/enterprise/scim/)). |
| `/api/ee/ssf/<stream_id>` | `POST` | The transmitter of a push stream, with the stream's bearer token ([Shared Signals](/enterprise/ssf/)). |
| `/api/ee/sso/saml/{id}/metadata` | `GET` | The SAML identity provider: the SP entity ID and metadata ([SAML](/enterprise/sso-saml/)). |
| `/api/ee/cloud/stripe/webhook` | `POST` | Stripe, signed with the webhook secret. |
| `/api/ee/teams/messages` | `POST` | Microsoft Teams: the bot's messaging endpoint ([Chat approvals](/enterprise/chatops/)). |
| `/api/ee/telegram/webhook/<organization id>` | `POST` | Telegram in webhook mode, with the secret header ([Chat approvals](/enterprise/chatops/)). |
| `/api/ee/itsm/jira/webhook/{org_id}` | `POST` | The Jira admin webhook, signed with the webhook secret ([Ticket systems](/enterprise/itsm/)). |
| `/api/ee/itsm/callback/jira` | `GET` | Atlassian returns the admin here after the OAuth connection ([Ticket systems](/enterprise/itsm/)). |
| `/api/ee/links/callback/<provider>` | `GET` | The provider returns a member here after linking an account; `<provider>` is `slack`, `teams`, `telegram`, `pagerduty`, `jira` or `servicenow` ([Linked accounts](/enterprise/chatops/#linked-accounts)). |
| `/api/ee/reports/runs/{id}` | `GET` | The download of a compliance report under `/api/ee/reports/` ([Compliance reports](/enterprise/compliance-reports/)). |

SAML and LDAP sign-in go through the core login paths `/api/sso/<kind>/…` ([API stability](/api-stability/#http)). The `POST` paths of Stripe, SCIM, Shared Signals, Teams, Telegram and Jira above take requests from any origin and check the caller themselves; every other changing request that a browser sends from another origin gets `403` ([Cross-origin requests](/security/#cross-origin-requests)).

## License format v1

A license token is `base64url(payload)` `.` `base64url(signature)`: an Ed25519 signature of the payload bytes, at most 16 KiB after trimming whitespace. The payload is a JSON object:

| Key | Value |
| --- | --- |
| `v` | `1`, the format version. Any other value is refused. |
| `id` | The license ID, 1 to 128 bytes. |
| `kid` | The ID of the issuer key that signed it. |
| `customer` | The customer name. |
| `aud` | The installation ID the license is issued for. |
| `issued_at`, `expires_at` | RFC 3339 times; `expires_at` is after `issued_at`. |
| `features` | At most 64 feature keys. A feature key a release does not know is accepted and grants nothing in it. |
| `limits` | `active_users` and `active_agents`, 0 or more; 0 means no limit. |

A payload with a JSON key not listed above is refused with `license: malformed`. A later format gets another `v`; every `1.x` release reads format v1. Upload errors and states: [License](/enterprise/license/).

## Deprecation

As in the core ([Deprecation](/api-stability/#deprecation)): a field, method, service or enum value to be removed gets the `deprecated` option and a note in the release notes, keeps working for at least two minor releases, and goes only in a new major version, for the protobuf API the package `werbot.ee.v2`. The same holds for the HTTP paths and the license format above.

## Version skew

- `werbot-server-ee vX.Y.Z` is built on the core release `vX.Y.*` and serves its `werbot.v1` and `gateway.v1` APIs unchanged.
- Server replicas and `werbot-server-ee web` run the same version N.
- A server accepts gateways N, N-1 and N-2, its own minor release and the two before it: `werbot-server-ee gateway` or `werbot-server gateway` ([Gateway versions](/gateway/#versions)). A gateway newer than the server is not supported.
- A client of `werbot.ee.v1` from an older `1.x` release works with a newer server.

## Not covered

These change in any release; the release notes list the changes.

- The `ee_` tables and their migrations. Use the API, not SQL.
- The snapshot parts and the module calls between the server and its gateways (`gateway.v1` `ModuleCall` payloads).
- The web UI: its pages and the `werbot.ee.v1` calls it makes beyond the services above.
