---
title: Data lifecycle
---

Werbot Cloud is not open yet. This page says how long it keeps the data of an organization, how the owner gets a copy, and what a suspension, a block and a deletion do.

## Retention by plan

| Data | Free | Team | Enterprise |
| --- | --- | --- | --- |
| Audit log and query log | 30 days | No limit in the plan | No limit in the plan |
| Session recordings | 7 days | No limit in the plan | No limit in the plan |

A plan can only shorten a period. Where the setting of the cloud for the audit log and the query log, or your own setting for recordings (**Settings, General, Session recordings**), is shorter, that one applies.

Werbot deletes what is too old once a day. For recordings the period begins at the end of the session. Audit events and queries go by whole UTC days. Deleted data cannot be restored.

A legal hold, a function of the plan Enterprise, keeps the recordings and events that it covers. A recording that a retention rule of that plan locked stays until its date.

A sign-up that nobody finished is removed about a day after its link expired. The operator can see refused sign-ups with the email address and the client address for up to 90 days.

## Backups

Werbot Cloud makes backups of its database. They hold what the database holds: the audit log, the query log, the settings, the stored secrets and the encryption key of the organization. When Werbot removes something from the database, it is gone from the backups after up to 43 days. For a deleted organization these days begin with the [removal](#delete-the-organization), not with the click on delete.

The recordings are not in these backups. The storage of Werbot Cloud has one copy of each recording, and nothing brings back a copy that is lost there. An [export](#export) that you download is a second one. On Team and Enterprise you can also keep new recordings in [your own bucket](/organization-data/#own-recording-bucket).

## Who can reach your data

Our support enters your organization through a [support access](/support-access/). An owner approves it, except for an emergency access, which an owner can turn off. The audit log of your organization shows it.

The people who run Werbot Cloud can also get into its servers, its database, its storage and its backups, for example to repair a failed update or to restore a backup. No owner of yours approves that, and your audit log does not show it. Werbot encrypts the secrets that it stores, the recordings and the exports, but the servers have the keys. Names, settings, the audit log and the query log are not encrypted by Werbot in the database.

## Change to a smaller plan

A plan gets smaller in these ways. The audit log of the organization shows each of them:

| Change | Audit event |
| --- | --- |
| A subscription ends, for example after a cancel | `billing.state` |
| A plan was [frozen for non-payment](/cloud/billing/#when-a-payment-fails) for 14 days | `billing.state` |
| An owner moves from Enterprise to Team | `billing.plan_change` |
| The operator changes the plan | `cloud.plan.change` |

The change itself deletes nothing. The next daily run deletes everything that is older than the new plan allows, also what was recorded under the old plan. This includes recordings in your own bucket. [Export](#export) what you want to keep before the change. A move between Team and Enterprise shortens no retention.

The rest stays:

- People, agents and gateway pools above the new limits stay and work. Only new ones are refused ([Above a limit](/cloud/plans/#above-a-limit)).
- The settings of an own recording bucket stay. New recordings go to the storage of Werbot Cloud. Recordings already in the bucket can be opened there until their period ends.
- The settings of functions that the new plan lacks stay, but the functions stop. Some of them protect access, such as approval chains and masking. [What stops](/failure-modes/#a-function-leaves-a-plan-and-comes-back) lists them.

People who sign in only through SAML or LDAP cannot sign in while the plan lacks these functions. Give them another way to sign in before the change. When a plan is frozen, or you cancel the subscription, the owners get a letter first, with a [link that sets a password](/cloud/billing/#letters-and-passwords) if no owner could sign in on Free without SAML or LDAP. A change of the plan by an owner or by the operator sends no such letter, and Werbot refuses one after which no owner could sign in.

## Export

An owner can download the data of the organization as one file, on every plan: **Settings, Organization data**, **Start export**.

| Rule | Value |
| --- | --- |
| Time from the start of one export to the next | 24 hours |
| Time to download a finished export | 7 days |

An export that failed usually does not count for the 24 hours. The page shows when the next one is possible. A newer export can replace an earlier one before its 7 days are over, so download the one that you want to keep.

The file has the audit log, the query log, the recordings and the settings, as far as retention has kept them. It has no stored passwords, keys or tokens, and it is not encrypted. The page shows **Not complete** when a recording could not be read. Everything about the content: [Export](/organization-data/#export).

## Suspension

The operator of Werbot Cloud can suspend an organization. Everybody is signed out at once and open sessions end. After that:

- members can sign in again and read what their role allows, recordings included;
- nobody can open a session or change a setting, apart from the decisions of the owners about [support access](/support-access/) and its settings for emergency access and [MSP access](/msp/#who-lets-the-msp-in);
- an owner can still start and download an export;
- a subscription goes on and is billed. An owner can cancel it in the [Billing Portal](/cloud/billing/#the-billing-portal);
- retention goes on, so old data is deleted as before.

A suspension has no end date and does not lead to a deletion by itself. When the operator ends it, the organization can be used again. What the suspension ended does not come back by itself: people sign in, agents are started and MCP clients are connected again.

### Block

In a serious case, such as abuse, the operator can block an organization. Then nobody can read, export or delete its data. Members can sign in, see that the organization is blocked, use their profile and change to another organization. An owner can still open the [Billing Portal](/cloud/billing/#the-billing-portal), because the subscription goes on. No data is deleted by retention meanwhile, and audit sinks wait. If you need your data, ask support for it in writing. [What stays open](/failure-modes/#a-blocked-organization) has the details.

## Delete the organization

An owner deletes the organization under **Settings, Organization data** and types its name to confirm. The page asks for your second factor if you have one or the organization requires one. Everybody is signed out at once, and open sessions end.

| Rule | Value |
| --- | --- |
| Time to restore a deleted organization | 30 days |

In this time only owners can open the organization: they can read it, export it and restore it with **Restore** in the banner at the top. The retention of the plan and that of recordings wait meanwhile. The page shows the date of the removal. It can be later than 30 days when the storage has to keep a recording longer. After a restore people sign in, agents are started and MCP clients are connected again, as after a suspension. An owner of 3 organizations on Free cannot restore a fourth one on Free ([plans](/cloud/plans/)), unless an [MSP](/msp/) created it. The deletion also [ends the subscription](/cloud/billing/#delete-the-organization) with its period. A deletion by the operator can only be taken back by the operator. If the paid period ended meanwhile, the plan is Free after the restore and the next daily run deletes data older than Free keeps, so [export](#export) before you restore.

After that date Werbot removes the recordings and exports in its storage, destroys the encryption key of the organization, and deletes its data and the accounts of members who belong to no other organization. This cannot be stopped or undone.

These stay, among others:

- your data in the [backups](#backups) of the database, for up to 43 days after the removal. The encryption key of the organization is in them too. Until then, whoever has such a backup and the [installation key](/organization-data/#keys) of the cloud can read what stayed;
- what lies in a bucket of your own, although most of it cannot be read without the key. Delete it yourself;
- accounts of people who also belong to another organization or were removed from yours before;
- files that you downloaded and events that your audit sinks received;
- the record in the log of the installation that the organization existed and was deleted.

An organization with an active legal hold cannot be deleted before the hold is released. The other refusals and all details are in [Suspend, delete and restore](/organizations/#suspend-delete-and-restore-an-organization) and [What the purge does](/organization-data/#what-the-purge-does).

## Organizations that nobody uses

Werbot deletes an organization on Free when nobody has used it for 90 days and it has no resources, gateways or sessions. An organization of an [MSP](/msp/) or with child organizations is not deleted this way.

| Rule | Value |
| --- | --- |
| Time without any use before the letter | 90 days |
| Time to sign in after the letter | 14 days |

Every owner gets a letter by email first. It names the last day to sign in. One sign-in of any member by then is enough to keep the organization for another 90 days. After that day Werbot deletes the organization and tells the owners by email. An owner can restore it within 30 days as after [any other deletion](#delete-the-organization), unless they own 3 other organizations on Free. A restored organization has another 90 days.
