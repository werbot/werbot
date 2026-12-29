# Support access

Support access lets a person who runs the installation work in your organization for a short time, to help you. [Instance admins](organizations.md#instance-admins) can ask for it. If a managed service provider (MSP) created your organization, its owners and admins can too: [below](#msp-access). An owner of your organization approves each request, with two exceptions that every owner gets an email about: an [emergency access](#emergency-access), and an entry of an MSP that an owner has allowed in advance. It ends by itself. Whoever controls the server can reach the data [without it](#who-controls-the-server).

Below, "you" is an owner or admin of the organization, and "support" is the person who has the access.

## The request

A request names:

- the organization;
- a reason of 10 to 1000 characters;
- the role, Admin or Member;
- a duration of 15 minutes to 4 hours;
- a ticket of up to 256 characters, if there is one.

A request waits 12 hours for a decision. After that it shows as **Expired**, as does a request that support takes back or whose person loses the right of an instance admin [in the web UI or over the API](organizations.md#take-the-right-away) or has the account deleted.

An instance admin can ask if they:

- have a second factor of their own (authenticator app or passkey);
- have an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any organization;
- are not a member of your organization.

A person has one open request per organization at a time, and can send at most 5 per clock hour to one organization, refused ones included. Sending a request needs a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions). An organization that is being deleted takes no request.

## The owner decides

When the installation can send email, every enabled owner gets one with the reason. Open **Organization, Security, Support access** (the email links there) and open the request. The window shows who asks, the role, the duration, the reason, the ticket and [what support can and cannot do](#what-support-can-and-cannot-do).

- **Approve** starts the access at once, for the duration that was asked. **Deny** refuses the request. If an owner denies the request, support cannot start an emergency access for 24 hours. The denial of an [MSP](#msp-access) request does not stop one.
- **Revoke** ends a running access at any time.
- Approve, Deny and Revoke ask for a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) if the owner has one or your organization requires it. Give every owner a second factor before you let support in.

Only owners decide. Admins see the same page and can only read it. Members do not see it.

While an access runs:

- every member sees the banner `Support access by <name> is active until <time>.`, which begins with `Emergency support access` for an emergency access;
- **Members** shows the person as `Support until <time>`;
- the session list and the audit log show what they did under their name and login. Events in the audit log also have their client address.

Where a chat channel of Werbot Enterprise is set up, owners who linked their chat account also get a private message. It has a link to the request and no Approve or Deny buttons, so nobody decides from a chat. Nothing goes to the shared chat.

After the approval, support opens your organization from their own one, with a second factor passed within the last 5 minutes. Neither a password nor your identity provider opens the access by itself, and a requirement of single sign-on does not apply to it.

## What support can and cannot do

> **Support does not change your settings.**
>
> **Support can** see your resources, members, settings, sessions and audit log; test connections that you have set up; connect to a resource only with access that a person in your organization gives; watch session recordings and live sessions. Each view of a recording or a live session and each connection test is written to your audit log.
>
> **Support does not see** passwords, keys and other secrets, the text of commands and queries outside a recording, or the full address of audit sinks and MCP servers.
>
> **Support cannot** change resources, addresses, logins or gateways; change members, roles, teams or sign-in; change policies, retention or legal holds; create keys or agents; approve requests; delete anything; export recordings, the audit log or reports.

The role of the request still applies, so a Member access does less than an Admin access. Support decides nothing for you: it approves no request, casts no vote and gets no approval email. It takes no place in your plan and is not counted as use. It cannot sign in the CLI or an agent to your organization.

To let support connect to a resource, do one of these:

- add a binding that names the person, on the **Access** tab of the resource, while their access runs;
- approve the access request that they make. This needs an [approval policy](jit.md#approval-policies) that covers them and the resource. The request always waits for a person of your organization, also where a policy would approve it by itself or an on-call schedule would. Break-glass is refused.

A binding to a team, the role, and a `permit` of a [custom Cedar policy](policies.md#custom-cedar) give support nothing. Rules that take access away, such as locks, command rules and MFA rules, apply to support as to everyone. Support connects in the web terminal or over SSH, and the session is recorded as any other. It cannot open a [web application](apps.md) or a [cloud console](idp-consoles.md) in the browser, and gets no token for a [cluster](kubernetes.md).

### Methods and paths

This is the whole list, together with the [calls open to anybody](#calls-open-to-anybody). Every other method and path is refused with `not allowed for support access`, one that a later release adds included.

| Support can | Methods and paths |
| --- | --- |
| See members and teams | `MemberService/ListMembers`, `TeamService/ListTeams` |
| See resources, hosts, gateways and certificate authorities | `ResourceService/ListResourceTypes`, `ResourceService/ListResources`, `ResourceService/GetResource`, `ResourceService/ListAccessibleResources`, `ResourcePresetService/ListResourcePresets`, `HostService/ListHosts`, `HostService/ListJoinTokens`, `GatewayService/ListGateways`, `GatewayService/ListJoinTokens`, `CAService/ListCAs` |
| See who may do what | `AccessService/ListBindings`, `ApprovalPolicyService/ListApprovalPolicies`, `LockService/ListLocks`, `PolicyService/GetResourceRules`, `PolicyService/ListCommandRules`, `PolicyService/ListClassRules`, `PolicyService/ListCustomPolicies`, `PolicyService/ListPathRules`, `PolicyService/ListTerminalRules`, `PolicyService/ListMFARules` |
| Try what your rules decide, without changing them | `PolicyService/CheckAccess`, `PolicyService/TestCommand` |
| See access requests and grants | `AccessRequestService/ListRequests`, `AccessRequestService/GetRequest`, `AccessRequestService/ListGrants` |
| See sessions and check that a recording is whole | `SessionService/ListSessions`, `SessionService/GetSession`, `SessionService/VerifyRecording` |
| See the audit log | `AuditService/ListEvents`, `AuditService/GetEvent` |
| See agents, their runs, and the MCP tools and whether you approved them | `AgentService/ListAgents`, `AgentService/ListRuns`, `AgentService/GetRun`, `AgentProfileService/ListAgentProfiles`, `MCPToolService/ListPins` |
| See settings, usage, email domains and CLI sessions | `SettingsService/GetSettings`, `UsageService/GetUsage`, `OrganizationService/ListDomains`, `CLISessionService/ListCLISessions` |
| See connected systems, without secrets | `IdentityProviderService/ListIdentityProviders`, `IdentityProviderService/GetIdentityProvider`, `AppService/GetOIDCClient`, `SecretStoreService/ListSecretStores`, `SecretStoreService/ListSecretStoreKinds`, `AuditSinkService/List`, `AuditSinkService/ListSinkKinds` |
| Test a connection that you have set up (Admin access) | `AuditSinkService/Test` |
| Ask you for access to a resource | `AccessRequestService/CreateRequest` |
| Connect to a resource that you let them use | `GET /api/terminal` |
| Watch a recording or a live session, after an owner's approval only; an MSP admin also with [standing access](msp.md#who-lets-the-msp-in) | `GET /api/recordings/{file}`, `GET /api/sessions/{id}/live` |
| See support requests | `SupportAccessService/ListRequests`, `SupportAccessService/GetRequest` |
| Handle what is their own: end their access, their sign-in and second factor, profile, SSH keys, requests, grants and sessions | `SupportAccessService/EndAccess`, `AuthService/GetSession`, `AuthService/Logout`, `AuthService/BeginStepUp`, `AuthService/CompleteStepUp`, `AuthService/ListMyOrganizations`, `AuthService/SwitchOrganization`, `MFAService/ListFactors`, `MFAChallengeService/GetChallenge`, `MFAChallengeService/ConfirmChallenge`, `ProfileService/GetProfile`, `SSHKeyService/ListSSHKeys`, `MCPUpstreamService/ListConnections`, `AccessRequestService/Cancel`, `AccessRequestService/RevokeGrant`, `SessionService/TerminateSession` |

With Werbot Enterprise:

| Support can | Methods and paths |
| --- | --- |
| See approval chains, on-call settings and moderation | `ApprovalChainService/GetChain`, `OnCallService/GetConfig`, `ModerationService/ListRules`, `ModerationService/ListModerations`, `ModerationService/GetModeration` |
| See access reviews and report schedules | `AccessReviewService/ListCampaigns`, `AccessReviewService/ListRuns`, `AccessReviewService/ListItems`, `ComplianceReportService/ListReports`, `ComplianceReportService/ListSchedules` |
| See retention, legal holds, password rotation and dynamic users | `RetentionService/ListRules`, `RetentionService/GetStorageStatus`, `LegalHoldService/List`, `LegalHoldService/ListLeft`, `RotationService/List`, `DynamicUsersService/List`, `DynamicUsersService/Get` |
| See masking rules and try one on their own text | `PIIService/ListRules`, `PIIService/TestRule` |
| See who can reach what and which access is unused | `PolicySimulationService/WhoCanAccess`, `PolicySimulationService/UnusedAccess` |
| See AI settings and ticket rules | `AIService/GetSettings`, `AIService/ListSummaryRules`, `ITSMService/GetPolicyTicket` |
| See connected systems, without secrets | `EnterpriseIdPService/ListIdPs`, `ScimService/GetToken`, `SSFService/ListStreams`, `ITSMService/GetConfig`, `KeyStoreService/List`, `ChannelService/GetChannel`, `AccountLinkService/ListLinks` |
| Test a connection that you have set up (Admin access) | `EnterpriseIdPService/TestConnection`, `ITSMService/TestConnection`, `KeyStoreService/Test`, `SSFService/VerifyStream` |

## What support does not see

- Secrets that Werbot stores: passwords, private keys, tokens. No method that support can call returns them.
- The text of commands, queries and tool arguments of other people, outside a recording. The web UI shows `Hidden from support`. Support reads the text of what they ran themselves during the present access.
- The full address of audit sinks, MCP servers and other resources with a URL, secret stores, the AI provider and the systems that Werbot Enterprise connects. Support reads the scheme, host and port. The address of an OpenID Connect provider and of a gateway is shown in full.

A recording and a live session show all that was on the screen, also a password or a key that somebody printed there. Output masking does not change a recording.

Text that people typed stays visible: reasons of requests, comments, tickets and names. Do not put a password into a reason. In an audit event of somebody else, support reads of a value with a URL only the scheme, host and port, and nothing when other words stand before the URL.

## Emergency access

An emergency access starts at once, without an owner, for at most 1 hour. Every enabled owner gets an email.

- It is possible once in 24 hours for an organization, whoever of the staff takes it. The 24 hours count from the start of the last one, also when it ended early.
- After an owner denies a request of support, no emergency access is possible for 24 hours from the last denial, for all staff. A normal request can still be approved. The denial of an [MSP](#msp-access) request does not count: to close emergency access, turn it off.
- It needs mail delivery (`WERBOT_SMTP_HOST`) and an enabled owner to write to.
- Emergency access does not open session recordings or live sessions.
- An owner turns it off: **Organization, Security, Support access**, **Emergency support access**, **Disabled**, **Save**. It is allowed until then. This also works while the organization is suspended or its plan is frozen, when no other setting but [**MSP access**](#msp-access) can be changed; an owner needs a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) as for every setting. An access that runs goes on until it ends or an owner revokes it.

When the email to an owner cannot be delivered, the access goes on, the request shows `Email to owners was not delivered` and the audit log has `support_access.notify_failed`.

## MSP access

An organization that an MSP created has a parent, the organization of that MSP. Its owners and admins can enter yours through a support access with the role Admin. The [list of what support can and cannot do](#what-support-can-and-cannot-do) applies to them unchanged: they can look and advise, and they change nothing.

- The request, the email and the banner (`MSP access by <name> of <MSP> is active until <time>.`) name the MSP, so you can tell it from support of the installation.
- With **MSP access** on **Approval**, the default, an owner decides about each entry. With **Standing** an entry starts at once and every enabled owner gets an email. Only an owner changes the setting, on the same page as emergency access.
- After you revoke or deny an entry, each entry of the MSP needs an approval for 24 hours, also with **Standing**.
- The person has to be an owner or admin of the parent, not an instance admin. The other conditions of [a request](#the-request) apply. An MSP has no emergency access.

Everything else about parents and children is in [Organizations of an MSP](msp.md).

## When access ends

- its time is over;
- an owner revokes it;
- support ends it;
- the person loses the right of an instance admin, or one of their own memberships is disabled or removed, or their role in an organization of their own changes from owner or admin to member, or such an organization signs them out (a password reset included);
- their account or your organization is deleted;
- for an entry of an MSP: your organization is [detached](msp.md#detach-a-child) from it.

The server refuses the next request at once. Sessions through a connected gateway end too: after a revoke within 2 seconds, with the end reason `terminated` or `access_revoked`; at the end of the time with the end reason `support_access` and the line `Session closed: support access ended`. A live view closes with [code `4003`](web-terminal.md#close-codes). After the end the gateway sends no more input to the target; what the machine of the target has already received stays there ([Ending sessions](jit.md#ending-sessions)).

Everything that hangs on the access goes with it: the bindings that name the person, their grants, their team memberships and their access requests. The audit events stay, and so does the support request with the name. When the account is deleted, the email address is erased from it.

## The audit log

Every event that support causes has `data.support_request_id`, with the exceptions under [Limits](#limits). Read them on **Audit**, or in your [audit export](audit-export.md).

| Event | When |
| --- | --- |
| `support_access.request` | Support asked for access. |
| `support_access.emergency` | Support asked for an emergency access. |
| `support_access.approve`, `.deny` | An owner decided. |
| `support_access.start` | The access began. |
| `support_access.end` | It ended. `data.reason` says why, such as `expired`, `ended` (by support), `account_deleted`, `organization_deleted`, `msp_detached`, `requester_disabled`, `requester_removed`, `requester_signed_out`, `requester_not_admin` or `msp_blocked` (the [MSP](msp.md#when-the-parent-loses-msp) was blocked). |
| `support_access.revoke` | An owner ended it. |
| `support_access.expire` | A request ran out without a decision, or nobody can use it any more. |
| `support_access.withdraw` | Support took a request back. |
| `support_access.notify_failed` | An email to an owner was not delivered. |
| `support_access.test` | A connection test, with the method and the object. Without the event there is no test. |
| `session.replay`, `session.observe` | Support opened a recording or a live session. The event is written before anything is shown. |

For an entry of an [MSP](msp.md#what-is-in-which-journal) the data also has `mode`, `msp_parent_org_id` and `msp_parent_org_name`.

When somebody closes an access that was already over, `data.access_lost` says why it ended.

The audit log of the installation has `instance.support_access.request`, `.emergency`, `.withdraw` and `.notify_failed`, with the organization and without the reason of the request. It has `.end` when support ends the access itself, and `.end` or `.expire` when the organization is deleted or detached from its MSP, or when its MSP is blocked. Decisions of an owner and an end by the clock are only in the audit log of the organization.

## My support requests

The person of support opens **Instance, My support requests** in their own organization:

- **Request access** opens the form and **Send request** sends it. With **Emergency access** ticked, that button reads **Start emergency access**.
- **Open organization** opens an active access.
- **End access** ends an active one, **Withdraw** takes back a pending one. Neither needs a fresh second factor.

An MSP admin has these three buttons on the page [**MSP**](https://docs.werbot.com/enterprise/msp/#enter) of the parent.

In your organization the banner of their own access has **End access** too. How to take the right away from somebody who leaves: [Offboard a person of support](organizations.md#offboard-a-person-of-support).

## Limits

- **A gateway without its link to the server** (a [gateway](gateway.md) is the program that connects to your resources) ends a session of support at the end of the access by itself, but does not learn of a revoke. With the [lock mode](jit.md#lock-mode) `strict` it ends the session 60 to 65 seconds after it notices the loss. It notices a closed connection at once and a silent line within 25 seconds, so the session can go on for up to 65 seconds after a connection closes and up to 90 seconds after a line goes silent. With `best_effort` the session goes on until the link is back or the access ends, at most 4 hours. Use `strict` where you let support in. While the server [waits for its operator](failure-modes.md#gateways-and-sessions-while-the-installation-waits), sessions end as with `strict`.
- **A gateway older than 1.3** does not know when an access ends. Without its link, only `strict` ends its sessions before the link is back. Its events of a pinned host key and of a changed MCP tool have no `data.support_request_id`.
- **Two more events have no `data.support_request_id`:** `workload_ca.create`, when a gateway creates the certificate authority for secret stores, and a report of a gateway that names no session and arrives more than a day after the access ended.
- **What somebody has watched** cannot be taken back.
- **The audit log** can be read page by page, although support cannot export it.
- **Connection tests:** 10 per clock hour for an organization, all of support together. Your own tests do not count.
- **`PolicySimulationService/WhoCanAccess`** (Enterprise) shares its limit of 20 calls an hour for an organization with your own policy simulations.
- **A suspended organization** still takes requests, also for emergency access, and its owners still decide and can turn emergency access off and change **MSP access**. A running access goes on until its end. Support can sign in again and read, but no session through a gateway runs.
- **A blocked organization** takes no requests, and nobody decides about one. A running access goes on until its end, but opens nothing while the organization is blocked.

## Who controls the server

Support access governs what people can do through Werbot. Whoever controls the server and the database of an installation does not need it to reach the data: no owner approves that, and the audit log of the organization does not show it. In your own installation these are your administrators, in Werbot Cloud the people who run it ([Who can reach your data](https://docs.werbot.com/cloud/data-lifecycle/#who-can-reach-your-data)).

## Calls open to anybody

Pages and sign-in calls that are open to anybody stay open to support too. A sign-in of a CLI or MCP client can be shown or refused there, never approved.

| For | Methods and paths |
| --- | --- |
| Sign-in and the links in emails | `AuthService/GetSetupState`, `AuthService/Setup`, `AuthService/StartLogin`, `AuthService/Login`, `AuthService/CompleteMFA`, `AuthService/RequestPasswordReset`, `AuthService/ResetPassword`, `AuthService/ConfirmEmailChange`, `AuthService/ListIdentityProviders`, `AuthService/LoginExternal`, `/api/oidc/`, `/api/sso/`, `/api/ee/sso/saml/`, `/saml/` |
| CLI and MCP sign-ins | `OAuthConsentService/GetAuthRequest`, `OAuthConsentService/DenyAuthRequest`, `OAuthConsentService/LookupDeviceCode`, `OAuthConsentService/DenyDeviceCode`, `/oauth/`, `GET /oauth/mcp-client`, `/.well-known/`, `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp` |
| The server and the web UI | `SystemService/GetVersion`, `SystemService/ListCountries`, `SystemService/GetClientIP`, `SystemService/GetFeatures`, `/`, `/healthz`, `/readyz`, `/install.sh` |
