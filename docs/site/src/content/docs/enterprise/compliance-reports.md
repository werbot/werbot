---
title: Compliance reports
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise builds audit evidence for SOC 2, ISO/IEC 27001:2022 and PCI DSS 4.0 from the live data of your organization. Each report has sections per control. Each section runs checks, and each check shows a status, a one-line summary and a sample of its evidence. It needs a [license](/enterprise/license/) with the feature `compliance_reports`. Without the feature, every call is refused with `feature not licensed`. While the license is expired, reports still run and download.

Owners and admins open **Activity, Compliance reports** (`/activity/reports`). The API is `werbot.ee.v1.ComplianceReportService`.

## Run a report

Pick a report in the list. Its drawer asks for:

- **From** and **To**: the period in UTC days. Both days are included, and a period has at most 400 days. A new run starts with the 90 days up to today.
- **Format**: **HTML for print**, **CSV** or **JSON**.
- **Resource**: only for **Who had access to a resource at a point in time**.

**Run** builds the report and **Download** opens it. The link works for 7 days and only for owners and admins of the organization. An organization can run 30 reports an hour; more are refused with `too many requests, try later`. Every run is audited as `report.run` with the report, the format and the period. A stored report cannot be changed.

| Message | What to do |
| --- | --- |
| `period must not exceed 400 days` | Pick a shorter period, or one where **From** is before **To**. |
| `resource_id is required for this report` | Pick a resource of the organization. |
| `report is too large` | The report is over 16 MiB. Pick a shorter period. |

## Reports and checks

| Report | Control | Checks |
| --- | --- | --- |
| SOC 2 logical access (CC6) | CC6.1 Logical access security | Access rights, Members without a second factor, Owners and admins |
| | CC6.2 User registration and removal | Member lifecycle events, Members inactive for 90 days |
| | CC6.3 Access authorization and review | Signed access reviews, Just-in-time approvals, Break-glass access |
| ISO/IEC 27001:2022 access control | A.5.15 Access control | Access rights |
| | A.5.16 Identity management | Member lifecycle events |
| | A.5.17 Authentication information | Members without a second factor |
| | A.5.18 Access rights | Signed access reviews, Just-in-time approvals, Members inactive for 90 days |
| | A.8.2 Privileged access rights | Owners and admins, Break-glass access |
| PCI DSS 4.0 access and logging | 7.2.4 Accounts and access privileges reviewed every six months | Signed access reviews |
| | 8.2.6 Inactive accounts removed or disabled within 90 days | Members inactive for 90 days |
| | 8.6.1 Interactive logins are managed | Interactive sessions |
| | 10.5.1 Audit log history kept for at least 12 months | Audit log retention and export |
| Who had access to a resource at a point in time | | Access at a point in time |
| Inactive accounts | | Members inactive for 90 days |
| Credential rotation | | Credential rotation |

Control names are short descriptions, not the text of the standards. The PCI DSS checks follow the requirements of SAQ D that Werbot has data for.

## Statuses

A check is `pass`, `attention` or `info`. `info` lists facts and has no rule.

| Check | Data | Status |
| --- | --- | --- |
| Access rights | Bindings, team memberships, grants and agent sponsorships of the organization | `info` |
| Members without a second factor | Enabled members without a passkey or a confirmed authenticator app; the organization's MFA requirement | `attention` when there is one |
| Owners and admins | Enabled owners and admins and whether each has a second factor | `attention` when one has none |
| Member lifecycle events | `member.*`, `scim.user.*` and `idp.recheck.revoke` audit events of the period | `info` |
| Members inactive for 90 days | Enabled members who joined over 90 days before **To** and have no activity since then: no web or CLI sign-in, session, web request or sponsored agent run | `attention` when there is one, or when the audit history starts after that day |
| Signed access reviews | Members with access, directly or through a team, and the [access review](/enterprise/access-reviews/) runs signed in the 183 days before **To** | `attention` when a member with access is in no item of such a run |
| Just-in-time approvals | Approvals created in the period; a self-approval is one the requester decided or voted for | `attention` when there is a self-approval |
| Break-glass access | Break-glass grants created in the period | `attention` when one is not reviewed |
| Interactive sessions | Terminal sessions started in the period and what allowed each: agent run, break-glass, approval, grant or binding | `info` |
| Audit log retention and export | `WERBOT_AUDIT_RETENTION` or the shorter [retention of the plan](/usage/#retention-by-plan), the [audit sinks](/audit-export/) and `export.gap` events of the period | `pass` when audit is kept 365 days or forever, or 90 days with an enabled audit sink of the `audit` category that is not failing, and there is no export gap; else `attention` |
| Credential rotation | The last `credential.rotate` result of each resource in the period | `attention` when a last result is not `done`, or when the audit history starts after **From** |
| Access at a point in time | Grants active at the end of the period, bindings that existed then (to the user, or to a team and its members then), and sessions open then | `info` |

Checks that read the audit log name where its history starts in their summary ("audit history starts 2026-01-01"). A check never passes for lack of history: **Members inactive for 90 days** and **Credential rotation** stay `attention` until the history covers their window.

Limits of the data:

- **Access at a point in time** uses the current resource labels. It follows grants and bindings, not custom Cedar policies, network rules or schedules. A binding removed when its team, user or resource was deleted, and a deleted team, are not traced.
- **Members inactive for 90 days** counts activity up to the time the report is built, also after **To**.
- **Signed access reviews** and **Access rights** use the current team members; Werbot keeps no history of team membership for them.

## Formats

- **HTML** is one page for printing or saving as PDF from the browser. It has no scripts and loads nothing.
- **CSV** has the header `control,check,status,total,summary,row,evidence` and one line per evidence row (`evidence` is `column=value; …`). A check without rows has one line with empty `row` and `evidence`. A cell that starts with `=`, `+`, `-`, `@`, a tab or a carriage return starts with `'`, so a spreadsheet shows it as text.
- **JSON** has `report`, `title`, `from`, `to`, `generated_at` and `sections` with `control`, `title` and `checks` (`id`, `title`, `status`, `total`, `summary`, `columns`, `rows`).

A check lists at most 50 evidence rows; `total` counts them all. Evidence names columns, and never holds secrets, sealed values, key ids or token hashes.

The download is `GET /api/ee/reports/runs/{id}`. HTML opens in the browser, CSV and JSON download as `<report>-<To>.<format>`. Responses are never cached and may load nothing. After 7 days the link answers 404.

## Schedules

The **Schedules** tab lists the schedules of the organization. **New schedule** asks for:

- a **Report**: any report that needs no resource;
- a **Format** and **Every**: day, week or month;
- **Recipients**: 1 to 50 owners and admins of the organization.

Creating or deleting a schedule asks for your second factor again. These actions are audited as `report.schedule.create` and `report.schedule.delete`. A schedule cannot be edited: delete it and create a new one. Deleting a schedule keeps the reports it already sent until their links expire. While the license is expired, schedules keep running and can be deleted, but no new one can be created.

Werbot checks for due schedules every hour. The first run is one period after creation. Each run covers the time since the previous run (one period for the first run, at most 400 days). Werbot emails the report link to the recipients who are still enabled owners or admins (the role is checked again at each delivery). A scheduled link works for 30 days. Each delivery is audited as `report.deliver`. Periods missed while the server was down are not caught up: the next run covers the whole gap.

## Suspended and deleted organizations

While an organization is suspended or waits for its deletion, no report is delivered and no member is disabled. The schedules stay due and deliver one report after the organization is resumed or restored. The 90 days without a sign-in count from the later of the last sign-in and the last return, in the report and when members are disabled. A report counted from the return says so. Stored reports cannot be downloaded meanwhile.

## Disable inactive members

A schedule of **Inactive accounts** can also disable the members it finds (PCI DSS 8.2.6). Only owners see **Disable inactive members** and can turn it on. Each run then:

1. Disables every enabled member inactive for 90 days, each in their own transaction ([Disabling a member](/sso/#disabling-a-member)): sessions, grants and agent runs end, and the audit event is `member.deprovision` with reason `inactive` and source `ee_reports:<schedule id>`.
2. Builds and sends the report. Its evidence gets an `action` column (`disabled`, `skipped: owner` or `skipped: busy`), and its summary counts the disabled and the skipped ones.

Auto-disable runs before the report is built and sent. If the report then fails, the members stay disabled, and the next report no longer lists them as inactive: they are disabled.

Owners are never disabled: they stay in the report as `skipped: owner`, for a person to act on. `skipped: busy` is a member whose data another change held at that moment: the next run tries again. Nobody is disabled, and the summary says why, while audit events are kept less than 90 days (`audit retention shorter than 90 days`) or the audit history of the organization is shorter than 90 days (`audit history shorter than 90 days`). The same holds for a report that is more than 24 hours late (`first report after an interruption`): the server was down, or the license, the plan or the organization was away, and members may not have been able to sign in. The next report in time disables as usual. Each run that was not refused this way is audited as `report.inactive.disable` with the number of members disabled and skipped. A disabled member can be enabled again on the **Members** page.

A member who could not sign in counts as inactive too, for example a member who only uses SAML or LDAP while the license or the [plan of the organization](/enterprise/#organizations-and-plans) lacked that feature for 90 days. The next run that is not more than 24 hours late disables them: with a daily schedule that can be a day after the features return, or within an hour when no report was missed. Delete the schedule before such a change; it can also be deleted while the plan lacks `compliance_reports`. Create it again once the members have signed in.

With plans of organizations, a schedule waits while the server cannot read the plan, for example when the source of plans fails. It runs at the next hourly check that can. A report made by hand answers `the plan of the organization cannot be read now, try again later`.
