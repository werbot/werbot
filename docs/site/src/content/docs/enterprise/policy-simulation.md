---
title: Policy simulation
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise can show what a policy change would do before you make it: it decides the access your organization recorded in the last days again with draft changes applied and lists the decisions that change. The same page tells who can reach a resource now and which bindings and grants nobody uses. Nothing on it is stored: drafts never become policies, and a simulation changes no policy, writes no audit event and reaches no gateway. It needs a [license](/enterprise/license/) with the feature `policy_simulation`. While the license is expired the page keeps working (it changes no setting); without the feature its calls are refused with `feature not licensed`.

Owners and admins open **Policies, Policy simulation**. The page has three tabs.

## Drafts

**Add draft** opens the editor: a kind, the object it replaces or deletes (or **New**), and its text. Choosing an existing object starts the draft from its current settings; **Delete it** removes the object instead. A draft is checked as the create call of its kind checks it, and drafts naming users, teams or resources of another organization are refused.

| Kind | Text | Object |
| --- | --- | --- |
| Custom policy | Cedar, as in [custom policies](/policies/#custom-cedar). | An enabled custom policy: a disabled one decides nothing, so it is not offered. |
| Command rule | The JSON of `CreateCommandRuleRequest`. | A command rule. |
| MFA rule | The JSON of `CreateMFARuleRequest`. | An MFA rule. |
| Resource rules | The JSON of `SetResourceRulesRequest` without `resourceId`: networks, countries and schedule. It replaces all three, so the editor starts from the resource's current rules. | The resource; there is no new one. |
| Access binding | The JSON of `CreateBindingRequest`. | A binding. |

The JSON is the core API request in its JSON form, as `{"subjectType": "user", "subjectId": "…", "resourceId": "…"}`. At most 20 drafts run together. **Run simulation** decides the recorded decisions of the last 1 to 90 days (**Days**) twice, under the live policy and with the drafts, and counts:

| Count | Meaning |
| --- | --- |
| Decisions checked | The recorded decisions decided again. |
| Skipped (SFTP) | SFTP operations: their file rules are not simulated, so they are left out. |
| Became allowed | Denied before, allowed with the drafts. |
| Became denied | Allowed before, denied with the drafts. |
| Obligations changed | Allowed neither before nor after, but what would allow it changed: a second factor or an approval is now needed, no longer enough, or another one. |

The table lists the newest changes, at most 20 of each kind, with the user (and agent), the resource, the operation, and the outcome before and after; the ids of the deciding policies are in the tooltip. A Cedar error in a draft is shown with its line and column.

### What is decided again

The recorded decisions are the allowed sessions, the session denials of policy (`denied`, `approval_denied`, `approval_timeout`) and the database queries the gateway decided, at most 40,000 of each, the newest; when there are more, the page says that only the newest were checked. The history is as long as the audit log keeps it: with `WERBOT_AUDIT_RETENTION` shorter than the window, the window is shorter too.

Each decision is decided again for its user (an agent with its sponsor), resource, operation, command and client address at the time it was recorded. Grants, locks, teams, agents and the GeoIP database are taken as they are now, not as they were. A second factor and an approval are never assumed: where the policy asks for them, the outcome is an obligation (`mfa`, `approval`) rather than an allow.

Not simulated: path, terminal and command class rules; grants, locks and approval policies as drafts; commands allowed or refused inside a session (`session.command_denied`); tool calls and file operations. `denied` is also the gateway's reason for refusals it cannot classify: such a denial is decided again on both sides, so it shows as a change only when a draft changes its outcome.

## Who has access

Pick a resource, a client IP address (yours by default) and optionally a time in UTC, then **Check access**. The list has the active members and the active agents of active sponsors that the live policy allows on the resource, as terminal sessions for members and command runs for agents, and those it would allow with a second factor or an approval, by login. Disabled members and frozen agents never appear.

## Unused access

Pick the days (1 to 90) and **Find unused access**:

- **Bindings** older than the window that no user of their subject used in it: no session of the user, or of a current member of the team, on the binding's resources. **Last used** is the last such session ever. Sessions of an agent count as use of its sponsor's bindings.
- **Grants** made in the window without a session of their user on their resource while they were valid (until revoked or expired).

## Limits and API

**Run simulation** and **Check access** share 20 calls an hour per organization; past that they answer `too many requests, try later`. Unused access has no such limit. The API is `werbot.ee.v1.PolicySimulationService` (`Simulate`, `WhoCanAccess`, `UnusedAccess`), for owners and admins; none of its methods changes settings, so none is refused while the license is expired.
