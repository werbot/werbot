---
title: On-call
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise asks PagerDuty who is on call when a person asks for access. By the mode of the approval policy, a requester who is on shift is approved until the shift ends, or the people on shift become approvers of the request. It needs a [license](/enterprise/license/) with the feature `oncall`.

## Connect PagerDuty

Open **Organization, On-call** (owners and admins; a change asks for your second factor again if you have one):

1. Create a REST API key in PagerDuty (**Integrations, API Access Keys**). Werbot only reads schedules, on-calls and their users, so a read-only key is enough.
2. Paste it into **PagerDuty API key**, pick the **Region** of your PagerDuty account (US: `api.pagerduty.com`, EU: `api.eu.pagerduty.com`) and press **Save**.

Werbot checks the key with PagerDuty before it stores it: a key PagerDuty refuses is answered with `pagerduty rejected the token`, and a PagerDuty that cannot be reached with `pagerduty unavailable`. The key is stored sealed with the [key of the organization](/organization-data/#keys). It is never shown again, never answered by the API and never logged; the audit event `oncall.config.set` names only the region. **Disconnect** deletes the key (`oncall.config.delete`): the policies keep their schedules but stop asking PagerDuty until a key is saved again.

## Account links

Members can link their PagerDuty accounts on **Profile, Linked accounts** by signing in at PagerDuty ([Linked accounts](/enterprise/chatops/#linked-accounts)). Werbot then matches a person on shift by the link first ([Who is on call](#who-is-on-call)). To turn it on:

1. Create an OAuth app in PagerDuty: a public client with PKCE (no client secret) and the scope `openid`. Use `https://<web>/api/ee/links/callback/pagerduty` as its redirect URL.
2. On **Organization, On-call**, fill in **OAuth client ID** with the app's client ID and **Account subdomain** with the `<subdomain>` of `<subdomain>.pagerduty.com` (lowercase letters, digits and dashes, at most 63).
3. Paste the **PagerDuty API key** again and press **Save**: every save of the PagerDuty settings needs the key.

A sign-in counts only for a PagerDuty user of that subdomain. An empty client ID or subdomain turns linking off; existing links stay but are not used. The audit event `oncall.config.set` names the region, the client ID and the subdomain.

## Policies

The **Policies** card lists the manual approval policies. Pick one to set:

- **Schedule IDs**: up to 10 PagerDuty schedule IDs, comma-separated, as PagerDuty shows them in the schedule URL (`PABC123`). Empty turns on-call off for the policy.
- **Mode**:
  - **Approve a requester on call**: when the requester is on shift in one of the schedules, Werbot approves the request with an `oncall` vote, and the grant ends when the shift ends.
  - **Add the people on call as approvers**: the people on shift become approvers of the request (of its current step under an [approval chain](/enterprise/approval-chains/)) and get the request email.

Changes are audited as `oncall.policy.set`. The API is `werbot.ee.v1.OnCallService` (`GetConfig`, `SetConfig`, `SetPolicyOnCall`).

When the license expires, requests keep asking who is on call. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. **Disconnect** (an empty key) and **Turn off** on a policy (no schedules) still work and are audited; saving a key, a region, the link settings or schedules is refused with `license expired`.

## Who is on call

When a person creates an access request under a policy with schedules, Werbot asks PagerDuty (`GET /oncalls`) for the people on shift now in those schedules, with their users. A shift that has started and not ended counts.

**Linked account first.** A person on shift matches the enabled member who linked that PagerDuty account, while [account links](#account-links) are on. A person without a link, or everyone while linking is off, falls back to the verified email.

**Verified emails only.** Otherwise a person on shift matches the enabled member of the organization whose **verified** email is the email of the PagerDuty user, compared without case. An unverified email never matches. An email becomes verified when its owner proves the mailbox ([Verified emails](/jit/#verified-emails)):

- accepting an invite sent to it;
- resetting the password through a link sent to it;
- following the link mailed to a new email set on **Profile**;
- signing in through an identity provider that vouches for it, when its organization verified the domain of the address or is the only organization: an OpenID Connect provider that sends `email_verified: true`, or a [SAML](/enterprise/sso-saml/) or [LDAP](/enterprise/sso-ldap/) connector, which treat the email they return as verified.

Microsoft Entra ID sends no `email_verified` over OpenID Connect, so Entra OIDC sign-ins verify nothing; use a SAML provider for Entra, or let the member reset the password once. The owner created at setup and members created by SCIM are unverified until one of the above. With several organizations, a member whose address only the provider of an organization without that verified domain vouched for does not match by email: link the PagerDuty account, reset the password once, or verify the domain.

**Shift end.** With **Approve a requester on call**, a requester on shift in several schedules is approved until the latest known end. A shift without an end (a permanent on-call) gives no end to the grant, so such a request stays manual.

## Limits and failures

- **5 seconds.** The whole PagerDuty lookup, all pages of the answer included (at most 5 pages of 100 on-calls), must finish within 5 seconds. Request creation waits for it.
- **60-second cache.** Each server process keeps the answer for an organization and its schedules for 60 seconds. A shift that ended is never used from the cache. A change of the PagerDuty settings drops the cache of that process; other replicas use theirs until it is 60 seconds old.
- **Rate limit.** PagerDuty allows 960 requests a minute per account API key. Werbot asks once per organization and set of schedules per cache period and process, up to 5 requests each time.
- **Failures leave the request manual.** When PagerDuty is down, slow, refuses the key or answers something unexpected, the request is created as without on-call and approvers decide it. Failures are not cached, and the server log records `pagerduty unavailable` with the error class only.

## When a requester on call is not approved

**Approve a requester on call** applies only to a person's own access request under a policy without `four_eyes` and without an [approval chain](/enterprise/approval-chains/). These stay manual: requests under four eyes or a chain, agent requests, command approvals and plans. It also needs a linked account or a matching verified email, and a known shift end, as above.

Werbot is tested against a stand-in that follows the PagerDuty REST API documentation; a check against a live PagerDuty account is on the release checklist.
