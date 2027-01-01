# Just-in-time access

Werbot can give access for a limited time instead of a permanent binding. A member asks for a resource, an approver decides, and the gateway cuts the session when the grant ends. This guide covers access requests, approval policies, break-glass, locks and the organization settings that bound them.

## Access requests

A member asks for access in the web UI (**Requests**, **New request**) or with [`werbot request`](cli.md#access-requests). A request names:

- **What**: one resource, or a label selector (`env=prod,team=db`) that covers every resource carrying those labels. A selector request needs a policy that covers every resource it matches.
- **Why**: a reason, up to 1024 characters. A policy can require it; break-glass always does.
- **How long**: a duration. Without one the organization default `grant_default_ttl` applies. A duration above the policy `max_duration` or the organization `grant_max_ttl` is refused (`duration exceeds <limit>`).
- **Which ticket**: optionally, the key of the ITSM ticket the access is for ([request ticket](#request-ticket)).

A request is possible only when an approval policy matches it. `werbot ls` and the API (`ListAccessibleResources`) mark such resources: `ACCESS` is `yes` for resources you can open now and `request` for resources you can ask for. `werbot ssh`, `ssh-config` and `connect` use only the resources you can open.

Where a module of an Enterprise build takes part in new requests (ITSM, on-call), only some requests are created at the same time ([scaling.md](scaling.md#postgresql)). The next ones wait up to 5 seconds and are then refused with `too many calls of this kind at the moment, nothing has changed, try again later`. Break-glass requests do not wait for the others; a person creates one of them at a time.

One person can make 300 requests a minute in an organization ([mfa.md](mfa.md#rate-limits)); the next one is refused with `too many requests for approval, try again in a minute`. The approvals that a rule asks for on a request to a [web application](apps.md) or on a [command in a cluster](kubernetes-sessions.md#rules-and-approvals) count in the same 300; past them the request or the command does not run and nobody is asked.

A request of a person with [support access](support-access.md) always waits for a person of the organization, also where the policy would approve it by itself. Break-glass is refused to them.

A request is `pending` until an approver decides or it expires. The requester can cancel it while it is pending. An approved request creates one grant per resource; a grant ends at its `expires_at`, on revoke or under a lock. Every step is audited: `access.request.create`, `access.request.approve`, `access.request.deny`, `access.request.cancel`, `approval.expire`, `access.grant.create` and `access.grant.revoke`.

With a module of an Enterprise build that computes risk, a request carries `risk` (0–100): the module sets `approval.risk` when the request is created and it never changes afterwards. The API returns it as `AccessRequest.risk` (unset when no module computed it, `internal/access/rpc_requests.go:241`), and the request drawer shows it as a **Risk** badge, red from 70.

Emails:

- `access_request` goes to every possible approver of a new request, with a link to `<WERBOT_WEB_URL>/activity/requests?id=<id>`.
- After 5 `access_request` emails from one requester to one approver within 10 minutes, the approver gets one `access_requests_waiting` email every 2 minutes instead of one for each further request. It says how many requests of the requester wait for the approver at that moment; when none does, there is no email. The requests of an agent count for its sponsor. All requests are on **Requests** at once.
- `access_decision` goes to the requester when a request is approved or denied.
- `break_glass` goes to every owner and admin when someone uses break-glass, always at once.

## Request ticket

A request can name the ticket it belongs to: a Jira issue key (`OPS-12`) or a ServiceNow number (`CHG0030001`). Type it in **Ticket key** of **New request**, pass `werbot request --ticket` ([cli.md](cli.md#access-requests)) or set `ticket` in `CreateRequest`; `AccessRequest.ticket` answers it.

- **Format.** A letter, up to 31 letters, digits or `_`, an optional `-`, then 1 to 12 digits. Spaces around the key are trimmed and an empty key means no ticket. Any other value is refused with `invalid ticket key` and nothing is stored (`internal/access/ticket.go:10`); the database holds the same check (`migrations/00560_approval_ticket.sql:5`).
- **Stored as a reference.** The key is kept with the request, shown in the request drawer on **Requests** and recorded as `ticket` in the `access.request.create` audit data when it is set (`internal/access/requests.go:212`). Without the Enterprise `itsm` module Werbot checks only the format, never the ticket itself.
- **Enterprise check.** The `itsm` module of an Enterprise build lets an approval policy require a ticket (`require_ticket`). A request under such a policy is refused with `ticket is required` when it names none; otherwise the module reads the ticket from Jira or ServiceNow when the request is created and refuses the request when the ticket is not found, belongs to another project or table, has a status the policy does not allow, is outside its time window or is not assigned to the requester. When the ticket system cannot be reached the request is refused with `ticket system unavailable` and nothing is stored ([failure-modes.md](failure-modes.md#failure-matrix)). The module checks the tickets of live grants every 5 minutes and revokes the grant of a ticket that was closed or no longer meets the policy; an outage never revokes.
- **Break-glass.** A break-glass request under a policy with `require_ticket` needs a ticket as well, and while the ticket system is unreachable it is refused like any other request (fail-closed, no exception for emergencies).
- **AI agents.** The MCP tool `request_access` takes an optional `ticket` ([agents.md](agents.md#tools), `internal/mcpserver/tools.go:113`); the server checks it like the key of any other request, so an invalid key is refused with `invalid ticket key` and an agent's request under a policy with `require_ticket` needs a ticket too.
- **Ticket votes.** With the `itsm` module an approval in the ticket (a Jira Service Management approval, a Jira status change or a ServiceNow approver) counts as a vote with `via` `jira` or `servicenow` only in a ticket Werbot created for the request under a policy with `approve_by_ticket`; a ticket the requester names never votes. It counts only when its author linked that Jira or ServiceNow account to their Werbot user and may decide the request's current step when Werbot reads it ([votes](#votes-and-approval-rules)); a decision of a later-step approver made before that step opens is counted when the step opens. A person votes once per request, so whoever approved in the ticket cannot deny the same request later, in the ticket or on **Requests**.

## Approval policies

Owners and admins manage approval policies on **Policies**, **Approval policies** (`ApprovalPolicyService`). A policy has:

| Field | Meaning |
| --- | --- |
| `name` | Unique in the organization, 1 to 63 characters. Policies are applied in name order. |
| `resource_selector` | Exactly one of: up to 100 resource ids, or 1 to 8 labels (`key=value`; a resource must carry every pair). |
| `requesters` | Who may ask: users, teams, `all_users`, `all_agents`. At least one. |
| `approvers` | Who decides: users and teams. Empty means every owner and admin. |
| `mode` | `manual` (an approver decides) or `auto` (approved at once). |
| `max_duration` | Longest grant, 1 minute to 14 days, default 8 hours. |
| `require_reason` | The request must give a reason. |
| `four_eyes` | The sponsor of an agent never decides that agent's requests: commands, queries, HTTP requests, plans and access requests. A request that nobody else can decide is refused. Without it the sponsor decides only [while nobody else can](#sponsors-of-agents). It also stops the [on-call auto vote](#votes-and-approval-rules). |
| `break_glass` | The policy allows break-glass requests. |
| `chat_approve` | Approvers may decide requests under this `manual` policy from a chat ([chat approvals](#chat-approvals)). Off by default; `auto` policies ignore it. |
| `auto_condition` | A Cedar condition that approves access requests under this `manual` policy without a vote ([auto-approval conditions](#auto-approval-conditions)). Unset by default. |

When several policies match one request:

- The request is approved automatically only when **every** matching policy is `auto`, or `manual` with an `auto_condition` that is true for the request. One other `manual` policy makes the request manual.
- The approvers are the union of the approvers of the manual policies; a manual policy without approvers adds the owners and admins.
- The shortest `max_duration` applies; `require_reason` and `four_eyes` apply when any matching policy sets them.

Rules that no policy changes:

- **No self-approval.** Nobody approves or denies a request they made themselves. For a request of an agent this holds for its sponsor, with [one exception](#sponsors-of-agents).
- **Nobody to ask.** When no one but the requester could approve (for example, the only owner asks for access), the request is refused with `no one can approve this request` and nothing is stored.
- **Decision time.** A decision checks the policies again against the current resources. Owners and admins may deny any request but their own; an agent's request counts as its sponsor's.
- **Timeout is a denial.** A pending request past its deadline (`request_pending_ttl`) becomes `expired` and never turns into an approval. The `approval.expire` job (River `maintenance` queue, every minute) marks such requests; an approval that reaches the server after the deadline fails.
- **Commands.** A command approval (an `approval` command rule or custom policy, [policies.md](policies.md#command-approvals)) is never approved automatically. Without a matching policy owners and admins decide. It waits `command_approval_ttl`.
- **Agents.** An AI agent asks through its sponsor: its access request needs a policy with `all_agents` among the requesters, and the grant belongs to the sponsor, so it also opens the resource to the sponsor's own sessions. The approvers of those policies also decide its commands; without such a policy the owners and admins do ([agents.md](agents.md#command-approvals)).

### Sponsors of agents

The sponsor of an agent decides the agent's request, an access request included, only when all of these hold:

- The policies make the sponsor an approver.
- No other enabled member could approve it. An owner or admin who may only deny does not count, and an approver that a module added does.
- No matching policy sets `four_eyes` or has a [module rule](#votes-and-approval-rules).

So in an organization with one owner and no other approver the owner decides for their own agents. As soon as a second approver exists, only that person decides, for waiting requests too. When the second one is disabled or removed, the decision goes back to the sponsor.

Werbot looks at each resource of a plan or of a request by labels alone. When the resources have different approvers and nobody but the sponsor covers all of them, the request is refused with `no one can approve this request`. The agent then has to ask for each resource. To rule the exception out, set `four_eyes` on policies with `all_agents` among the requesters.

### Auto-approval conditions

A `manual` policy may carry an `auto_condition`: one Cedar expression on the request `context`, for example `context.risk < 30`. When an access request is created, each matching policy counts as automatic if it is `auto` or its condition is true; the request is approved at once only when every matching policy counts as automatic. The condition is decided once, at creation; later edits of the policy change only new requests.

- **Scope.** Only access requests. Break-glass requests, command approvals and plans are never approved by a condition.
- **Attributes.** The attributes come from the modules of an Enterprise build (`sdk.PolicyContext`); the core defines only `risk` (a number 0–100, `internal/policy/approvalcond.go:14`). The risk computed at creation is stored in `approval.risk` and never changes.
- **Without a module the attribute is missing, and a condition that reads it is false**: the request stays manual. A provider that fails, panics or times out adds no attribute, with the same result ([failure-modes.md](failure-modes.md)). Fail-closed holds only for conditions that read the attribute: a condition that does not, such as `true` or a negated `context has risk` (built with `has` or `||`), is true without any module and approves like `mode = auto`. Only owners and admins with a fresh second factor can set one, as they can set `auto`.
- **Grammar.** One expression of 1 to 1024 bytes without `{`, `}`, `;` or `@`, else `auto condition must be a single Cedar expression`. It is checked against a schema whose context has only the core attributes with their types; an unknown attribute or a wrong type is refused with `invalid auto condition: <Cedar error>` (`internal/policy/custom.go:71`). At evaluation any error makes the condition false (`internal/policy/approvalcond.go:26`).
- **Not with a module rule.** A policy has either a module `rule` or an `auto_condition`, never both (`approval rule and auto condition cannot be combined`); a condition on an `auto` policy is refused with `auto condition applies only to manual policies`.
- **Changes.** Every create and update of a policy needs a fresh second factor, removing a condition included (`UpdateApprovalPolicy` with `auto_condition: ""`; an update without the field keeps it). `approval_policy.create` and `approval_policy.update` audit the condition as `auto_condition` (`""` for none, `internal/access/policies.go:248`).

## Votes and approval rules

Every approve or deny is a **vote**: one row per person and request in `approval_vote`, with the step it was cast on, the decision, a comment and `via` (where it came from: `ui` for **Requests** and the API, `oncall` for the on-call module, or a module's own channel). A person votes at most once per request (`you have already voted on this request`). The request shows its votes, its current step, the step deadline and its rule (`AccessRequest.votes`, `step`, `step_deadline`, `rule`; **Requests**, the request drawer). Only those who see a request see its votes. Each vote is audited as `access.request.approve` or `access.request.deny` with `{kind, comment, via, step, result}`, where `result` is the status after the vote (`internal/access/vote.go:76`).

- **Core rule.** A policy without a `rule` uses the core rule: the first vote of someone allowed to decide decides the request (`internal/access/rulevote.go:34`). This is the behaviour of the sections above.
- **Module rules.** A module of an Enterprise build can set `rule` on a `manual` policy (an `auto` policy never has one: the database refuses it, `approval rules apply only to manual policies`). Requests under that policy are then decided by the module's rule, for example an approval chain of several steps with N of M approvals each. The rule is fixed when the request is created, together with a snapshot of what the rule needs, at most 64 KiB (`internal/access/rulesafe.go:29`); later edits of the policy, its chain or team membership change only new requests. Two matching policies with different rules refuse the request (`conflicting approval rules`). A rule that fails, panics or answers nonsense denies the request, and the vote's audit carries `rule_error: true`. The requester (for an agent: its sponsor) never votes under a module rule, whatever `four_eyes` says.
- **Step deadlines.** A rule can give each step a deadline. A step past its deadline ends the request as `expired`, never as approved; the `approval.expire` job records it with `{kind, step}`, and a vote after the deadline is refused with `request expired`.
- **Owners and admins deny.** An owner or admin may deny any request but their own under any rule, including a module rule they are not part of; such a deny ends the request at once. An owner or admin who already voted on a request cannot vote on it again, a deny included (`you have already voted on this request`); another owner or admin can still deny it.
- **Added approvers.** A module may add approvers to the current step of a pending request. Only enabled members count, never the requester; an added approver sees the request and decides on its step.
- **On-call auto vote.** The Enterprise on-call module may cast an `oncall` vote for a requester who is on shift. It counts only for a person's own access request under the core rule and a policy without `four_eyes` (`internal/access/decide.go:85`); the module limits the grant to the end of the shift.
- **Unavailable rule.** When the module that set a rule is not loaded or its license feature is not granted, new requests under the policy are refused with `approval rule unavailable` and approvals of pending ones are refused the same way; an owner or admin can still deny them, and they still expire ([failure-modes.md](failure-modes.md)). An owner or admin removes the rule on **Policies**, **Approval policies** with **Reset to core rule** (`UpdateApprovalPolicy` with `rule: ""`, fresh MFA, audited as `approval_policy.update` with `rule: ""`); requests created before keep their rule. The API never sets another rule: any value other than `""` or the current rule is refused with `approval rule is managed by its module`. An update without `rule` keeps it.

### Verified emails

Modules that match people by email, such as on-call, and the [cloud consoles that go by the email](idp-consoles.md#consoles-that-need-a-verified-email) trust only a **verified** email (`users.email_verified_at`; `Identity.UserByVerifiedEmail` finds the enabled member of the organization with that verified email). An email becomes verified when its owner proves the mailbox:

- accepting an invite sent to it (`internal/identity/verified.go:27`, called by `AcceptInvite`);
- resetting the password through a link sent to it, while it is still the user's email (`internal/identity/reset.go:70`);
- signing in through an identity provider of the organization that verified the domain of the address, or of the only organization, that vouches for it and gives the user's own email (`internal/identity/external.go:108`). OIDC providers vouch with the `email_verified` claim; Microsoft Entra ID sends no such claim, so its logins verify nothing. SAML and LDAP connectors treat any email the IdP or directory returns as verified.
- following the link mailed to a new email set on **Profile** (`ConfirmEmailChange`, `internal/identity/email_change.go`).

A new email on **Profile** takes effect only through that link, so it is always verified. Setup, SCIM provisioning and user creation alone leave it unverified. Marks set before this rule, or while the installation had one organization, stay.

### Chat approvals

An Enterprise build with the `chatops` feature posts approvals to Slack, Microsoft Teams or Telegram with approve and deny buttons. A press is a vote with `via` set to the channel (`slack`, `teams`, `telegram`), and it counts only when all of these hold:

- the person linked their chat account on **Profile** and is an enabled member of the request's organization;
- `chat_approve` is on for **every** `manual` policy that governs the request; one such policy without it, or no matching `manual` policy at all, refuses the vote. A plan needs it for the command of every step (`internal/access/match.go:149`);
- the vote passes every check of a vote on **Requests**: who may decide the current step, no self-approval, `four_eyes`, the request's rule. The one check it skips is fresh MFA, which **Requests** asks for on approve and deny (`internal/app/freshmfa.go:14`).

Without `chat_approve` the vote is refused with `chat approval is disabled by policy` before every other eligibility check (`internal/access/decide.go:74`), so an owner or admin cannot deny from a chat either; the message then carries only a link to the request. A refused vote changes nothing. A person votes once per request, so whoever approved from a chat cannot deny the same request later, in the chat or on **Requests**.

After 5 messages about the requests of one person to one approver, or to the shared chat, within 10 minutes, a channel sends that approver or chat one summary every 2 minutes instead of a message for each further request. It names the requester, says how many requests wait at that moment and links to the list on **Requests**; when none waits, or the organization is not active, there is no summary. Requests in a summary have no buttons in the chat. The requests of an agent count for its sponsor, and each channel counts by itself. Break-glass always has its own message at once.

Owners and admins turn `chat_approve` on in the policy form on **Policies**, **Approval policies**. The checkbox shows only with the `chatops` feature; turning it on asks for a confirmation that approvers will decide without MFA, and saving needs fresh MFA like every policy change. `approval_policy.create` and `approval_policy.update` audit its value.

## Plan approvals

An agent that reaches an `approval` step can ask for all its steps at once with `propose_plan` ([mcp-remote.md](mcp-remote.md#propose_plan)). The plan is one pending approval of kind `plan` on **Requests**. Rules:

- **Who decides.** Only someone allowed to approve every step, including the steps the policy allows or denies. The sponsor of the agent may only [while nobody else can](#sponsors-of-agents) decide any of the steps. A plan whose steps have different approvers, and none for all of them, is refused. Those who may approve get the request email; no decision email is sent for a plan.
- **What it covers.** Only steps whose decision at proposal time was `approval`, in the same run and on the same resource. The decision of each step is fixed when the plan is proposed. `allow` steps need no approval and `deny` steps stay denied.
- **Exact match.** A step matches the exact canonical text: a command as given, a query in the gateway's canonical form, a request of a `site` as method, canonical path, query sorted by key and the SHA-256 of its body. A change of that text changes the match, so the step asks for a new approval (fail-safe). That includes `USE <db>` on MySQL, `SELECT <n>` on Redis and another `$db` on MongoDB.
- **Duration and repeats.** The plan covers its steps from approval until its `ttl` (`1m` to `1h`, default `1h`) or the end of its run, whichever comes first, and only for its own run. Until then the run may repeat a covered step any number of times without a new approval: who approves "create a server" allows several. A shorter `ttl` narrows this. The gateway decides every repeat on its current policy, so a lock or a new `deny` rule still stops it. An approval of a single operation works the same way for 10 minutes after the decision ([agents.md](agents.md#command-approvals)). A pending plan waits at most `request_pending_ttl`, or until its run ends if that is sooner.

## Organization settings

Owners and admins set these on **Settings, General**. Durations are typed as text (`30s`, `15m`, `2h`, `14d`).

| Setting | Default | Range | Meaning |
| --- | --- | --- | --- |
| `grant_default_ttl` | `8h` | above 0, at most `grant_max_ttl` | Grant length when a request names none. |
| `grant_max_ttl` | `14d` | `1m` to `14d` | Longest grant, whatever the policy says. |
| `request_pending_ttl` | `1h` | `1m` to `24h` | How long a request waits for a decision. |
| `command_approval_ttl` | `5m` | `30s` to `1h` | How long a command approval waits for a decision. |
| `lock_mode` | `best_effort` | `best_effort`, `strict` | What gateways do while their tunnel to the server is down ([lock mode](#lock-mode)). |
| `mask_output` | `agents` | `agents`, `all`, `none` | Whose exec output the gateway masks ([output masking](policies.md#output-masking)). |

## Break-glass

Break-glass is emergency access without waiting for an approver. It needs a policy with `break_glass` that covers the resource and lists the user as a requester.

- The reason is required; the grant lasts at most 1 hour (1 hour when no duration is given).
- The request is approved at once and audited as `access.break_glass`; owners and admins get the `break_glass` email.
- Sessions under a break-glass grant are recorded as usual, and their `session.start` audit event carries `data.break_glass = true`.
- One person can make 30 break-glass requests a minute in an organization, apart from the 300 other requests ([mfa.md](mfa.md#rate-limits)). All agents of a person share 30 more. The next one is refused with `too many requests for approval, try again in a minute`. The first refusal of a minute is audited as `access.request.limit`, the others are not.
- The grant is marked `needs_review`. An owner or admin reviews it on **Requests** (`ReviewBreakGlass`, audited as `access.break_glass.review`). The grant owner never reviews their own break-glass.

## Grants

`ListGrants` shows grants: a member sees only their own, owners and admins see all. The grant owner, an owner or an admin can revoke a grant (`RevokeGrant`). A revoked or expired grant opens nothing.

## Locks

A lock refuses access at once, above every binding and grant. Owners and admins manage locks on **Locks** (`LockService`). Each lock has a target, a required reason and an optional expiry; without an expiry it stays until deleted.

| Target | Effect |
| --- | --- |
| `user` | Every gateway session of the user. API calls of the user are not blocked. |
| `team` | Every gateway session of the team's members. |
| `resource` | Every session to the resource. |
| `grant` | The grant opens nothing while the lock lasts. |
| `cli_session` | Connections made with the certificates of that CLI session, and new certificates for it (`cli session is locked`). Also the sessions of its tokens on [web applications](apps.md#ci-and-agents) and [clusters](kubernetes.md#tokens-sessions-and-access), and new cluster tokens. Other logins of the same user keep working. |
| `agent` | Every run of one AI agent ([agents.md](agents.md#kill-switch)). |
| `agent_run` | One run of an agent. |
| `agents_of_user` | Every agent of one sponsor; the sponsor's own sessions keep working. |
| `all_agents` | Every agent of the organization; takes no target id. |

The target `mfa_device` is the id of a passkey of a member: the lock refuses that passkey for every MFA step ([mfa.md](mfa.md#locking-a-passkey)).

Locks are audited as `lock.create` and `lock.delete`.

### Revoking a CLI session

Revoking a CLI session (Profile, CLI sessions, or `logout`) refuses its next API request and its next gateway connection, but open connections made with its certificate keep running, as do open watches of a cluster it signed in to; requests to a cluster are refused within 30 seconds. To end them too, lock the CLI session on the **Locks** page or with `LockService` (`target_type = cli_session`). The CLI session id is the target of its `cli_session.revoke` event on the **Audit** page (hover the short id to see all of it). See [security.md](security.md#cli-sessions-and-user-certificates).

## Ending sessions

The gateway checks every open session again whenever its policy changes and when a grant or lock expires:

| Event | Session ends within | `end_reason` |
| --- | --- | --- |
| A grant expires | 1 s after `expires_at` | `access_revoked` |
| A grant is revoked | usually 2 s | `access_revoked` |
| A lock is created | usually 2 s | `access_revoked` |
| `strict` lock mode, tunnel down | 60 to 65 s after the gateway notices the tunnel loss (checked every 5 s) | `policy_stale` |
| The [installation waits for its confirmation](failure-modes.md#gateways-and-sessions-while-the-installation-waits) | The same, with both lock modes | `policy_stale` |
| A [support access](support-access.md) ends at its time | At that time, also without the tunnel | `support_access` |
| A support access is revoked | 2 s | `terminated` or `access_revoked` |

- When the access ends, the gateway closes its connection to the target and sends no more input. It cannot take back what the machine of the target has already received: a program there that reads slowly can go on reading such input for some tens of seconds.
- A revoked grant and a new lock reach the gateway with the next policy snapshot; in a very large organization this can take more than 10 seconds ([scaling.md](scaling.md#postgresql)).
- Expiry uses a timer on the gateway, set from the last snapshot. It fires even when the server is unreachable.
- The gateway compares whole seconds: a grant ends at the second of its `expires_at`, never later.
- Expiry is measured by the gateway clock. Keep the gateway hosts on NTP ([gateway.md](gateway.md#lock-mode-and-clock)).

## Lock mode

Revokes and locks reach a gateway through its tunnel. While the tunnel is down, a gateway cannot learn about them:

- `best_effort` (default): open sessions keep running on the last snapshot until the tunnel is back. Grant expiry still ends sessions on time.
- `strict`: when the tunnel has been down for more than 60 seconds, the gateway ends every session with `policy_stale`. The gateway checks every 5 seconds, so sessions end 60 to 65 seconds after it notices the loss: at once when the connection closes, within 25 seconds when the line goes silent. A reconnect resets the wait.

While the server waits for the [confirmation of the installation](failure-modes.md#gateways-and-sessions-while-the-installation-waits), gateways on other hosts have no tunnel either, and open sessions end as with `strict`. A revoke or a lock from this time is stored, and the web UI says that these gateways do not have it yet.

New sessions are refused while the tunnel is down in both modes ([failure-modes.md](failure-modes.md)).

## Command line

CLI: [cli.md](cli.md#access-requests).

## Enterprise

N-of-M approvals, multi-step approvals and periodic access reviews are Enterprise features, and so are [chat approvals](#chat-approvals) and ticket checks and ticket approvals ([request ticket](#request-ticket)).
