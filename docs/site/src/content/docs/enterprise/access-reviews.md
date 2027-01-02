---
title: Access reviews
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise can review the access rights of your organization on a schedule. A campaign lists the rights in its scope at each run. Its reviewers keep or revoke each right, and its signers sign the finished run, which then never changes. It needs a [license](/enterprise/license/) with the feature `access_reviews`.

Everyone opens **Activity, Access reviews**. **My items** lists what you have to decide; **Runs** lists the runs you review or sign (owners and admins see every run); owners and admins also get **Campaigns**.

## Campaigns

Owners and admins click **New campaign**:

| Field | Meaning |
| --- | --- |
| Name | 1 to 128 characters, unique in the organization. |
| Resources in scope | All resources, 1 to 100 resources, or 1 to 8 labels that must all match. |
| Teams | At most 100 teams: the rights of these teams and of their current members. Empty: the whole organization. |
| Review | Any of **Bindings**, **Team memberships**, **Grants** (live time-limited grants) and **Agent sponsorships** (active agents of their sponsor); at least one. |
| Reviewers | **Resource owners**, **Team leads** or **Chosen users**, see below. |
| Fallback reviewers | At most 100 users who review an item the mode finds nobody for. |
| Every N months | 1 to 12 months between runs; 0 runs once. |
| Due in days | 1 to 90 days, at most 28 days per month of the period. |
| When overdue | **Keep undecided** or **Revoke undecided** items once the run is due. |
| Signers | At most 100 users and 100 teams who sign the run off. |

Creating, changing and deleting a campaign ask for your second factor again and are audited as `access_review.campaign.create`, `access_review.campaign.update` and `access_review.campaign.delete`, with the campaign's name. `access_review.campaign.update` also has `enabled`: whether a run is still planned after the change; it is also false for a one-time campaign that has had its run. A campaign that has runs cannot be deleted: its runs are the evidence of the review. To stop such a campaign, set **Every N months** to 0: no further run is planned, and its runs stay. Changing a one-time campaign before its first run keeps that run planned. The first run is planned when the campaign is saved; **Start run** starts one at once and takes the place of a planned run that is already due, so the server does not start a second one.

## Reviewers

Each item gets its reviewers when the run starts:

- **Resource owners**: the members whose login is the value of the label `owner` of one of the item's resources.
- **Team leads**: the members of the item's team (for a team membership) or of the subject user's teams who have the organization role owner or admin. Teams have no roles of their own. A right of a team itself has no team lead: it goes to the fallback.
- **Chosen users**: the users of the campaign.

When the mode finds nobody, the fallback reviewers review the item, then every owner and admin. The subject of an item never reviews it: not the user, and no member of a subject team. Disabled members never review and get no email. An item nobody can review is decided only by **When overdue**. Reviewers get an email with a link to the run when it starts.

## Decisions

A reviewer clicks **Keep** or **Revoke** on an item, with an optional comment of up to 1024 characters. **Keep** can later become **Revoke**; **Revoke** is final. A revoke asks for your second factor again and removes the right at once, in the same transaction as the decision: the binding is deleted, the grant revoked, the team membership removed or the agent frozen, audited as the core audits that removal with the reason `access_review:<run>`. A right that is already gone is marked so. Every decision is audited as `access_review.item.decide`.

A revoke removes the whole right, not only the resources the item lists. An item lists the resources of the right within the campaign's scope. When a binding or a team membership also reaches resources outside that scope, for example a label binding or a team with more bindings, the item is marked **+N outside**. The revoke confirmation then says that the right reaches N more resources and that all of it is removed.

What a revoke changes right away: the policy snapshot is rebuilt once the transaction commits, and the gateways end the affected sessions with the reason `access_revoked`. SSH certificates already issued to the user (valid for an hour) stay valid until they expire, but the policy refuses new connections with them. OAuth and API tokens are not rights to resources: a revoke does not touch them.

## Overdue runs

Once an hour the server settles the runs past their due time and starts the runs of campaigns whose next run is due. After a run starts, the next one is planned a whole number of periods after the first planned run, at the first such time still ahead. Periods missed while the server was down are not caught up: one run starts, then the campaign keeps its own schedule.

An overdue run with **Revoke undecided** revokes its undecided items as the system; with **Keep undecided** they are kept. Either way the run is shown **Overdue**, audited as `access_review.run.overdue` with the counts of kept and revoked items, and can still be signed. The signers get an email when their run goes overdue.

Overdue revokes fail closed. When the core refuses to remove a right, that item stays undecided and the right stays; the run stays open, and the next hourly pass tries again. Any other failure of a pass is logged and retried the same way.

## After an interruption

The hourly check marks each open run that it can serve. When the last mark, or the start of the run, is more than two hours old, the server was down, had no license with the feature, or did not know the plan of the organization. The next check then adds the whole time since that mark to the deadline of the run before it settles overdue runs, so the reviewers have the time they had left. After more than 24 hours without a mark the new deadline is also at least 24 hours ahead. The audit log has `access_review.run.extend` with `run_id` and `due_at`, by the system. An interruption of up to two hours moves no deadline: a run that fell due in that time is settled.

A run that started before the upgrade to the version with these marks has none until the first check. If it is past its deadline then, it gets 24 hours once.

## Plans of organizations

When the [plan of an organization](/enterprise/#organizations-and-plans) lacks `access_reviews`, its campaigns start no run and its open runs are paused: reviewers cannot decide, and no overdue rule revokes. The server notices this, and the return of the function, at its hourly check. On the return each deadline moves by the time the run was paused, to at least 24 hours ahead, and the audit log has `access_review.run.extend` with `run_id` and `due_at`, by the system. A function that goes and returns between two checks moves no deadline, so a run that falls due in that time is settled.

While the server does not know the plan, for example when the source of plans fails after a restart, the hourly check leaves the organization out: it settles no run, holds no deadline and starts no campaign. Reviewers can decide. The first check that knows the plan goes on by it, and [adds the time](#after-an-interruption) when that took more than two hours.

## Suspended and deleted organizations

While an organization is suspended or waits for its deletion, reviewers cannot decide and campaigns cannot be changed. The hourly check starts no run and holds the deadlines of the open runs. After the organization is resumed or restored, each run gets the paused time back, to at least 24 hours ahead. A run whose deadline passed while the organization was away, or that falls due within a day after the return, gets 24 hours more.

## Sign-off

A signer (one of the signer users or a member of a signer team) can sign a run off once every item is decided: **Sign off** on the run page, with an optional comment and your second factor again. A signer who reviews no item sees only the counts of the run. A signed run never changes: no decision, no sign-off again.

The sign-off stores a digest: the hex SHA-256 of one line per item, sorted by item id, `id|kind|subject_id|target_id|decision|decided_by|decided_at` and a newline, with `decided_at` in UTC RFC 3339 with nanoseconds and `decided_by` empty for a decision of the overdue rule. The run page shows it, and the audit event `access_review.sign_off` has it with the counts of kept and revoked items, so you can recompute it from the stored items and compare.

## License

While the license is expired, campaigns cannot be created or changed. A recurring campaign can still be stopped: **Stop schedule** sets it to run no more and changes nothing else. Deleting a campaign without runs, scheduled and manual runs, decisions, overdue revokes and sign-off keep working. Without the feature every call is refused with `feature not licensed`. While the license lacks the feature no check runs. The first check under a new license [gives the open runs that time back](#after-an-interruption). The API is `werbot.ee.v1.AccessReviewService`.
