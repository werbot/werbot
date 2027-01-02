---
title: API limits
---

Werbot Cloud is not open yet, and these numbers can still change. They bound what the web interface, the CLI, agents and your scripts ask of the API. SSH, database and other sessions that are open do not count, whatever goes through them.

## Requests per minute

| Plan | Requests per minute | Time for a query |
| --- | --- | --- |
| Free | 600 | 10 seconds |
| Team | 3000 | 20 seconds |
| Enterprise | 6000 | 30 seconds |

The requests of all members and agents of an organization count together. The allowance fills evenly: after a pause you can send a full minute of requests at once, then on Free 10 a second. The key of the limit in a [plan](/cloud/plans/) is `api_rate`.

A request above the limit gets the status `429` with the header `Retry-After`, which says after how many seconds to try again. Clients of the API see the code `resource_exhausted` and the text `too many requests`. Nothing was changed, so send the same request again after the pause. A script that polls should wait at least some seconds between two requests, and longer after each `429`.

An agent or a script in a loop can use up the allowance of the whole organization. You can still stop it: signing out, listing and switching your organizations, confirming your second factor, listing and terminating sessions, creating a lock, listing and ending the runs of agents, revoking a CLI session, denying a request, revoking a grant or a support access and removing a member count apart. For these every member has an allowance of the same size, which agents cannot use.

Requests without a session, such as a sign-in, count by the address they come from: 1200 per minute for an IPv4 address or an IPv6 network of the size /64. Sign-ins and other steps have [stricter limits](/mfa/#rate-limits) of their own.

### What is approximate, and what does not count

- Each replica of the server counts for itself. With N replicas an organization can get up to N times the number, depending on how its requests are spread. Do not rely on more than the number in the table.
- Requests of a directory (SCIM), webhooks of other services, the MCP endpoint `/mcp` and SSH connections over the relay do not count. They have limits of their own.

## Time for a query

A request can ask the database several things. Each single query may take the time in the table; its key in a plan is `statement_timeout_ms`. A query that takes longer is ended, and the request gets the code `unavailable` with the text `busy, try again later`. The same happens when the query waits that long for another change to finish, so another try often works. If it does not, ask for less: a shorter period or a narrower filter. [Exports](/organization-data/) and reports run in the background and have times of their own.

## Your own installation

An installation of your own has no limit per organization and gives every query 30 seconds. The limit of 1200 requests per minute for an address without a session holds there too. Behind a proxy or a load balancer set `WERBOT_TRUSTED_PROXIES`: without it the server sees all visitors under the one address of the proxy, and they share those 1200 requests. [Configuration](/configuration/#behind-a-reverse-proxy) says how.
