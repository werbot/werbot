---
title: Plans
---

Werbot Cloud is not open yet. An organization that [signs up](/cloud/signup/) there will start on the plan Free, and the limits can still change. An installation of your own has none of these limits.

## Limits of Free

| Limit | Free | What it counts |
| --- | --- | --- |
| `active_humans` | 5 | People who were active in the last 30 days, and members who joined in them. |
| `active_agents` | 5 | Agents that were active in the last 30 days, and agents created in them that are not frozen. |
| `gateway_pools` | 1 | Gateway pools. |
| `audit_retention_days` | 30 | Days that audit events and queries are kept. |
| `recording_retention_days` | 7 | Days that session recordings are kept. |
| `relay_connections` | 25 | Sessions open at the same time over relayed SSH connections. Web terminals do not count. |
| `own_storage` | 0 | Own S3 bucket for recordings: 0 is not allowed, 1 is allowed. |
| `api_rate` | 600 | [API requests per minute](/cloud/api-limits/). |
| `statement_timeout_ms` | 10000 | Milliseconds that [one database query of a request](/cloud/api-limits/#time-for-a-query) may take. |

Free has the functions of the Community edition. An organization on Free also sends at most 10 [invitations](/organizations/#names-and-invitations) an hour. A person who owns 3 organizations on Free cannot create another one, or restore a deleted one on Free, before moving one of them to a paid plan or deleting one. Organizations that an [MSP](/msp/) created do not count for this.

## Team and Enterprise

Neither plan limits people, agents, gateway pools, relayed sessions or [retention](/cloud/data-lifecycle/#retention-by-plan), and both allow an own recording bucket. Team has the functions of the Community edition, Enterprise also those of [Werbot Enterprise](/enterprise/). Both have [higher limits for API requests](/cloud/api-limits/#requests-per-minute). An owner subscribes and moves between these two plans under **Organization, Billing**: [Billing](/cloud/billing/).

## Above a limit

A full limit refuses what is new and never ends what exists. This also holds after a change to a smaller plan. Members sign in, existing agents run, and open connections go on.

| Limit | What a full limit refuses |
| --- | --- |
| `active_humans` | Inviting a person, accepting an invitation, the first sign-in through an identity provider that adds a member, enabling a disabled member |
| `active_agents` | Creating an agent, unfreezing one |
| `gateway_pools` | Creating a gateway pool |
| `relay_connections` | Opening another relayed SSH connection |
| `own_storage` | Setting or changing an own recording bucket. New recordings go to the storage of Werbot Cloud. |
| `api_rate` | More API requests, until some seconds later |
| `statement_timeout_ms` | The request whose query takes longer. That query changes nothing. |

The two retention limits refuse nothing: Werbot [deletes older data](/cloud/data-lifecycle/#retention-by-plan) once a day.

Owners and admins see a banner when the active people or agents reach the limit, and all numbers under **Organization, Usage**. Somebody who was active in the last 30 days keeps the place for those 30 days, also after you remove them. The exact rules, with the exceptions: [Usage and limits](/usage/).
