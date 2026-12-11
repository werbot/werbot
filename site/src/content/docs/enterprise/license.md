---
title: License
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise modules work only with a license. A license is a signed token issued for one installation of `werbot-ee`. Werbot checks it offline and never calls the vendor. Editions, modules and the full rules: [Werbot Enterprise](/enterprise/).

## Get a license

1. Sign in as an owner of the installation's first organization (the one created at setup) and open **Organization, License**.
2. Copy the **Installation ID**. A license is issued for this ID and works only on this installation.
3. Send the ID to Werbot sales or support. You get a license token: one line of text.

The ID is stored in the database. A restored backup or a copy of the database has the same ID and accepts the same license, so use a copy only to replace the installation.

## Upload

Paste the token into **License token** on the license page and press **Upload**. Werbot asks for your second factor again if you have one or the organization requires one for owners. The page then shows the state, the customer, the expiry date, the licensed features, the limits and the current usage. Every server replica and gateway picks the license up within seconds; nothing needs a restart.

A token that is refused shows why:

| Message | What to do |
| --- | --- |
| `license: malformed` | The text is not a license token. Paste the whole token again. |
| `license: unknown key` | The token is signed with a key this Werbot release does not know. Upgrade Werbot or ask for a new token. |
| `license: bad signature` | The token was changed. Paste the original token. |
| `license: wrong installation` | The token is for another installation ID. Ask for a token for this ID. |
| `license: expired` | The expiry date has passed. Ask for a renewal. |

Every owner can see the license page. Only owners of the installation's first organization can upload a license or delete it: the license covers the whole installation. Owners of other organizations see the license read-only, with a note that only owners of the first organization manage it.

## States

| State | When | What happens |
| --- | --- | --- |
| `none` | No license. | Enterprise modules are stopped. Werbot works as the Community edition. |
| `valid` | More than 30 days before the expiry date. | Everything works. |
| `warning` | Within 30 days before the expiry date. | Everything works. Owners and admins see a banner; owners get an email every 7 days. |
| `grace` | Within 14 days after the expiry date. | Everything works. Owners and admins see a banner; owners get an email every 7 days. |
| `expired` | 14 days or more after the expiry date. | Modules keep working as configured, but their settings are frozen. |

The banners read:

- `warning`: "Enterprise license expires on {date}."
- `grace`: "Enterprise license expired on {date}. Grace period ends on {graceEnd}."
- `expired`: "Enterprise license expired. Module settings are frozen; access controls keep working."

## Frozen settings

After the grace period, protections, sign-in through Enterprise modules and exports keep working exactly as configured. Only changes to module settings are refused with `license expired`, except turning things off: an audit sink of a module kind may be disabled or deleted, [dynamic database users](/enterprise/dynamic-db-users/) and [password rotation](/enterprise/rotation/) may be turned off for a resource, [moderation rules](/enterprise/moderation/) may be deleted, [PII rules](/enterprise/pii/) may be turned off or deleted, and [key stores](/enterprise/kms/) may be tested or deleted. [Retention rules](/enterprise/worm/) may be deleted, and legal holds may still be created and released. [Access review](/enterprise/access-reviews/) campaigns (`access_reviews`) may be stopped, or deleted when they have no runs, and runs, decisions, overdue revokes and sign-off go on; [compliance report](/enterprise/compliance-reports/) schedules (`compliance_reports`) may be deleted, and reports, deliveries and auto-disable go on; [policy simulation](/enterprise/policy-simulation/) (`policy_simulation`) has no settings and keeps working. Upload a renewed license to change them again.

## Limits

A license may limit the number of active users and active agents over the last 30 days. Usage over a limit never blocks anyone: owners and admins see a banner ("Active users {users}/{usersLimit} or agents {agents}/{agentsLimit} exceed the license. Access is not blocked."), and owners get an email at most once every 7 days. Ask for a license with higher limits.

## Delete

**Delete** on the license page removes the license after a confirmation: "Delete the license? All Enterprise modules stop until a new license is uploaded." The state becomes `none` and every module stops within seconds. Module data stays in the database and comes back with a new license.
