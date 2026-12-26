---
title: Plans
---

Werbot Cloud is not open yet. An organization there will start on the plan Free, and its limits can still change. An installation of your own has none of these limits.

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
| `api_rate` | 600 | API requests per minute. Werbot does not check this limit yet. |

Who takes a place and what a full limit refuses: [Usage and limits](/usage/).
