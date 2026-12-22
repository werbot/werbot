---
title: Ticket systems
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise connects access requests to Jira (Cloud, Data Center, Jira Service Management) and ServiceNow. It needs a [license](/enterprise/license/) with the feature `itsm`. An approval policy can:

- **require a ticket**: a request names a ticket key, and Werbot lets it through only while the ticket meets the policy's rules;
- **create a ticket**: Werbot opens a ticket for each request that waits for approval and moves it when the request ends;
- **approve in the ticket**: an approval or denial in that created ticket counts as a vote.

Without the module a request still takes a ticket key, as a reference only ([request ticket](/jit/#request-ticket)).

## Ticket rules of a policy

Owners and admins open **Policies, Ticket rules** and pick an approval policy. **Ticket** is one of:

| Mode | What happens |
| --- | --- |
| No ticket | The policy has no ticket rules. |
| Require a ticket | A request needs a ticket of the Jira project or ServiceNow table, in one of the **Allowed statuses** (1 to 20), optionally inside a change window and assigned to the requester. |
| Create a ticket | Werbot opens a ticket in the Jira project or ServiceNow table for each request that waits for approval. **Approve in the ticket** makes its approvals count as votes. |

Saving asks for your second factor again and is audited as `itsm_policy.set` or `itsm_policy.delete`. The system must be set up first (`ticket system <system> is not configured`). **Approve in the ticket** is refused with **Require a ticket** (`approve_by_ticket requires a ticket created by werbot`), and for Jira it needs a service desk or an approve status in the settings (`jira approval mode is not configured`). The API is `werbot.ee.v1.ITSMService` (`GetPolicyTicket`, `SetPolicyTicket`).

### Require a ticket

The requester types the key in **Ticket key** of **New request**, or passes `werbot request --ticket OPS-12` ([CLI](/cli/#access-requests)). When the request is created, Werbot reads the ticket from the system and checks, in this order:

1. the ticket exists (`ticket <key> not found`) and belongs to the project or table (`ticket <key> is not in <project>`);
2. its status is allowed (`ticket <key> status "<status>" is not allowed`). The status matches by name, ignoring case, or by the Jira status id, since Jira may translate status names;
3. the window: the value of the start field is at or before now and the value of the end field after now (`ticket <key> is outside its window`). Both fields must hold a date and time; an empty field, a date without a time or a value Werbot cannot read is outside the window;
4. **The ticket is assigned to the requester**: the assignee is the account the requester linked on **Profile, Linked accounts** in this organization (`ticket <key> is not assigned to the requester`). Werbot never matches an assignee by email or name.

A request without a key is refused with `ticket is required`. A refused request stores nothing: no request, grant, email or audit event.

When several policies with ticket rules match a request, they must name the same system, project or table and window fields, and a required ticket must have a status that every requiring policy allows; otherwise the request is refused with `conflicting ticket requirements`. The rules are saved with the request, so a later change of the policy applies to new requests only.

**Revocation.** Every 5 minutes the `itsm.grant_check` job reads the ticket of every approved request with live grants again. When the ticket is gone, closed into a status that is no longer allowed, outside its window or assigned to someone else, Werbot revokes the grants of that request, audited as `access.grant.revoke` with `source: "itsm"`, and the gateway ends their sessions ([ending sessions](/jit/#ending-sessions)). A ticket system that cannot be reached never revokes anything. Jira answers `404` both for a deleted issue and for an issue the API account may not see, so an API account that loses access to a project revokes the grants of its tickets.

**Break-glass** gets no exception: a break-glass request under a policy that requires a ticket needs one too, and it is refused while the ticket system is down.

**AI agents** name a ticket through the optional `ticket` argument of the MCP tool `request_access` ([tools](/agents/#tools)). It is checked like the key of any other request, and an agent's request under a policy that requires a ticket needs one too: without it the request is refused with `ticket is required`.

### Create a ticket

Werbot opens the ticket within 30 seconds of a request that waits for approval (the `itsm.sync` job). A request that is already decided when the job gets to it gets no ticket: one approved at once (an `auto` policy, break-glass, an on-call approval at creation) or decided on **Requests** before the job's next run. Werbot opens:

- Jira: an issue of the project, of the **Issue type** in the settings (`Task` when empty), or a Jira Service Management request when the settings name a service desk and request type;
- ServiceNow: a record of the table.

The summary is `<login> requests access to <resource>`, the description the reason and the link to the request. When the request is approved, denied, expires or is canceled, Werbot adds a comment (a work note in ServiceNow) and moves the ticket to the status or state set under **Move a created ticket to**, when one is set. Werbot creates the ticket after the request is stored: a ticket system that is down delays the ticket, never the request.

When a created ticket is gone (deleted, moved, or hidden from the API account: Jira and ServiceNow answer `404`), Werbot stops reading and moving it and audits `itsm_ticket.gone` with the approval, system and key. Its decisions no longer count; approvers decide on **Requests**.

### Approve in the ticket

With **Approve in the ticket**, Werbot reads the decisions of each created ticket every 30 seconds:

- Jira Service Management: the approvals of the request (`approved` approves, `declined` denies);
- Jira Software: a change of the issue to the **Approve status** or the **Deny status** of the settings;
- ServiceNow: the approver records of the record (`sysapproval_approver`, `approved` or `rejected`).

A decision counts only when its author linked that Jira or ServiceNow account on **Profile, Linked accounts**, is an enabled member of the organization and may decide the current step of the request; the requester never counts. It is cast as a vote with `via` set to `jira` or `servicenow` and passes every check of a vote on **Requests** ([votes and approval rules](/jit/#votes-and-approval-rules)). A decision that does not count is audited once as `itsm_vote.ignore` with the reason `not_linked` or `not_eligible`. A person votes once per request, so whoever approved in the ticket cannot deny the same request later.

Under an approval chain of several steps, a decision counts on the step its author may decide. An approver of a later step who decides in the ticket while an earlier step is still open is not counted yet: Werbot audits it once as `itsm_vote.ignore` with `not_eligible`, reads it again on every run, and counts it at the first read after their step opens.

A vote in the ticket has **no Werbot MFA**: whoever controls the Jira or ServiceNow account can vote. Turning **Approve in the ticket** on asks for a confirmation; keep it off for policies of critical resources.

Limits of the decision read: Werbot never reads decisions in part. A ServiceNow record with 100 or more approver records, a Jira Service Management request whose approvals take more than one page, a Jira Cloud issue whose history is longer than 10 pages, and a Jira Data Center issue whose history comes back shorter than its total are treated as a ticket system that is unavailable: their decisions do not count, the read is tried again in a later run, the organization's other tickets wait for the next run, and approvers decide on **Requests**.

## Settings

Owners and admins open **Organization, Ticket systems** and pick Jira or ServiceNow. **Save** asks for your second factor again and is audited as `itsm_config.set` with the names of the secrets sent, never their values. **Disconnect** deletes the settings and secrets of the system (`itsm_config.delete`). The API is `werbot.ee.v1.ITSMService` (`GetConfig`, `SetConfig`, `StartOAuth`, `TestConnection`).

- **Secrets are write only.** API tokens, client secrets and the webhook secret are stored sealed with the [key of the organization](/organization-data/#keys). The page shows only which secrets are set; leave a secret empty to keep the stored one.
- **A new URL needs the secrets again.** When the site or instance URL changes, the stored secrets of that system are dropped unless the same save sends them, so a secret never reaches another host.
- **Test connection** calls the system with the stored settings and shows the failed call as `<system> <operation> <reason>`, where the reason is the HTTP status code, `timeout`, `network` or `answer` (an answer Werbot cannot read); it never shows an answer body or a secret.
- **URLs to register** shows the callback URLs and the Jira webhook URL of the organization.

Werbot calls Jira and ServiceNow over `https` only, without redirects, with a 10-second timeout and answers of at most 4 MiB. Addresses on private networks are refused, so a Jira Data Center or ServiceNow instance must be reachable on a public address, or the operator of the server lists its host name or network in `WERBOT_SAFEHTTP_ALLOW` ([private addresses for modules](/configuration/#private-addresses-for-modules)). Link-local addresses and the cloud metadata addresses (`169.254.169.254`, `fd00:ec2::254`, `100.100.100.200`) stay refused.

When the license expires, the settings and ticket rules become read only. Ticket checks, votes and revocations keep working. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. **Disconnect** still deletes the settings of a system (`SetConfig` with an empty config of the system and no secret, audited as `itsm_config.delete`), and **Remove rules** still removes the ticket rules of a policy (`itsm_policy.delete`). Saving settings or rules is refused with `license expired`, also a switch from **Require a ticket** to **Create a ticket**: it opens tickets for every request. After a disconnect, requests under ticket rules of that system are refused with `ticket system <system> is not configured` until it is set up again.

## Jira Cloud

**Site URL** is `https://<site>.atlassian.net`. Werbot signs in in one of two ways (**Sign-in**):

- **API token**: an Atlassian account and its [API token](https://id.atlassian.com/manage-profile/security/api-tokens). Fill in **Account email** and **API token or personal access token**.
- **OAuth app**: an OAuth 2.0 (3LO) app in the Atlassian developer console with the scopes `read:jira-work`, `write:jira-work`, `read:servicedesk-request`, `write:servicedesk-request` and `offline_access`. Fill in **OAuth client ID** and **OAuth client secret**, save, then press **Connect Atlassian** and consent. Atlassian returns you to the settings; a refusal shows its reason:

| Code | Meaning |
| --- | --- |
| `state` | The connection expired or was started by another session. Start again. |
| `denied` | You refused the consent. |
| `exchange` | Werbot could not finish the connection with Atlassian. |
| `site` | The Atlassian account has no access to the site. |
| `forbidden` | Only an owner or admin connects Jira. |
| `expired` | The license has expired. |

Atlassian replaces the refresh token on every use; Werbot stores the new one. A refresh token that Atlassian no longer accepts makes Jira unavailable until an admin connects again (the server log says `jira oauth needs reconnect`). Changing the site, deployment or sign-in drops the connection.

The account or app needs to browse the projects, create issues, comment on them and transition them; for Jira Service Management, to create and read requests and their approvals.

**Account links** use the same OAuth app with the scopes `read:me` and `read:jira-user`. Register both callback URLs of the Jira tab on the app: `https://<web>/api/ee/itsm/callback/jira` (connection) and `https://<web>/api/ee/links/callback/jira` (account links). Where the console takes only one callback URL, register the account-link one and sign Werbot in with an API token.

**Webhook** (optional): Werbot reads the tickets every 30 seconds anyway; a webhook makes a decision count within seconds. In Jira, add an admin webhook for issue updates with the **Webhook URL** of the Jira tab (`https://<web>/api/ee/itsm/jira/webhook/<organization id>`) and a secret, and save the same secret as **Webhook secret** (16 to 256 characters). Werbot accepts only events signed with that secret (`X-Hub-Signature: sha256=…`) and takes an event only as a signal: it reads the issue again through the API before it counts anything.

**Jira Service Management**: fill in **Service desk ID** and **Request type ID** (both or none). Created tickets are then requests of that service desk, and their approvals are the decisions.

## Jira Data Center

**Deployment** Data Center signs in with a personal access token: fill in **API token or personal access token**. Werbot uses the REST API v2 and reads tickets every 30 seconds; a webhook only helps on Data Center versions that sign their webhooks the way Jira Cloud does.

For account links, create an incoming OAuth 2.0 application link in Jira (scope `READ`) with the redirect URL `https://<web>/api/ee/links/callback/jira`, and fill in **OAuth client ID** and **OAuth client secret**.

## ServiceNow

**Instance URL** is your instance, for example `https://<instance>.service-now.com`. Werbot signs in with the OAuth client credentials grant, which needs:

- the Washington DC release or later, with the system property `glide.oauth.inbound.client.credential.grant_type.enabled` set to `true`;
- an OAuth application with an **OAuth Application User** whose roles let it read the ticket tables, `sysapproval_approver` and `sys_user`, and create and update records of the tables Werbot opens tickets in.

Fill in **OAuth client ID** and **OAuth client secret**. The same application links members' accounts: add `https://<web>/api/ee/links/callback/servicenow` as its redirect URL. The project of a rule is a table, for example `change_request`; an allowed status matches the record's `state` by its label or its value, and **Move a created ticket to** sets that field.

## Linked accounts

Every member opens **Profile, Linked accounts** and links their Jira or ServiceNow account by signing in there ([linked accounts](/enterprise/chatops/#linked-accounts)). The link is what makes a ticket assignee the requester and a ticket decision a member's vote. Werbot keeps only the account id; the sign-in token is used once and never stored.

## When a ticket system fails

| Failure | Effect |
| --- | --- |
| Jira or ServiceNow down, slow (10 s), or refusing the credentials | A request under a policy that requires a ticket, break-glass included, is refused with `ticket system unavailable` and nothing is stored. Requests under other policies are not affected. |
| Same, for created tickets | The ticket, its decisions and its moves wait for the next run (every 30 seconds); approvers can always decide on **Requests**. |
| Same, for revocation | Nothing is revoked; the next check (every 5 minutes) tries again. |

Ceilings: a ticket decision counts within 30 seconds (seconds with a Jira webhook), a closed ticket revokes its grants within 5 minutes plus the gateway's 2 seconds. Werbot is tested against stand-ins that follow the Jira, Jira Service Management, Atlassian and ServiceNow documentation; a check against live systems is on the release checklist.
