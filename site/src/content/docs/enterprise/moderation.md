---
title: Moderated sessions
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise can hold a session until moderators watch it. A rule names whose sessions on which resources wait, who moderates them and how many moderators must be present. Moderators see the session live in the browser and can pause or end it. It needs a [license](/enterprise/license/) with the feature `moderated_sessions` and gateways that run `werbot-server-ee`.

## Rules

Owners and admins open **Policies, Moderation rules** and click **New rule**:

| Field | Meaning |
| --- | --- |
| Name | 1 to 63 characters, unique in the organization. |
| Who | All users, or users (at most 100) and teams (at most 20). |
| Resources | 1 to 100 resources, or 1 to 8 labels that must all match. |
| Sessions | **Terminal** (resources with a terminal: SSH, Telnet), **Database** (resources of the databases category) or both. |
| Moderators | Users (at most 100) and teams (at most 20). Nobody moderates their own session. |
| Moderators needed | 1 to 5: the session starts once this many moderators watch it. |
| Join timeout | 1 minute to 1 hour, default 5 minutes: how long a session waits for its moderators. |
| Pause timeout | 1 minute to 1 hour, default 10 minutes: how long a session may stay paused. |

A rule that names fewer moderator users than it needs and no team can never start a session; the editor warns about it. The session's own user does not count either. When several rules cover a session, the one that needs the most moderators applies. An organization has at most 100 rules.

Creating, changing and deleting a rule ask for your second factor again and are audited as `moderation_rule.create`, `moderation_rule.update` and `moderation_rule.delete`. A change applies to sessions that start once the gateways have the new snapshot. The API is `werbot.ee.v1.ModerationService` (`ListRules`, `CreateRule`, `UpdateRule`, `DeleteRule`).

## What the user sees

- **Terminal.** The terminal prints `Waiting for moderator… <url>` and waits. Once enough moderators joined, the session starts as usual.
- **PostgreSQL.** The client gets its login accepted, then `werbot: Waiting for moderator… <url>` as a `NOTICE`; `psql` prints it. The login completes once the session may start. A client `connect_timeout` counts the wait: leave it unset or longer than the wait ([databases](/databases/)).
- **Other databases.** Only a terminal and a PostgreSQL client can be shown a wait. Another database connection is refused with `moderation required: retry when a moderator joins <url>`, and the moderators get the request. Once enough of them joined it, the user's next connection within the join timeout starts, as soon as one of them watches it live (within 15 seconds).
- **Timeouts.** No quorum within the join timeout ends the wait with `moderation timed out: no moderator joined`. A pause longer than the pause timeout ends the session with `moderation timed out: session paused too long`.

## Moderators

Moderators get a notification through the organization's [approval channels](/enterprise/chatops/) with a link to the session; there is no email. For one waiting user on one resource, moderators get at most one notification a minute.

**Moderation** in the menu lists the sessions waiting, running and paused under the rules, and the open requests of other databases: owners and admins see all of them, a member those they moderate. **Open** shows the session:

- **Join as moderator** needs a fresh second factor and opens the live view: the terminal's window and output, or the query log lines of a database session, the moderators present and a log of joins, leaves, pauses and resumes.
- **Pause** (with a reason) holds the user's input and the target's output at the gateway; the terminal prints `Session paused: <reason>`. **Resume** lets them through again (`Session resumed`).
- **Terminate** (with a reason, after a confirmation) ends the session; the terminal prints `Session closed: terminated by moderator`, followed by the reason when one was given.
- On an open request of another database, **Join as moderator** joins the request. When the user connects again, the page moves to the new session and joins it.

When the last moderator leaves a running session, it pauses (`all moderators left`) until a moderator joins again or the pause timeout passes. A pause a moderator made stays until a moderator resumes it.

A session takes at most 16 moderators. A slow moderator's browser loses output; the session never waits for it.

## Restricted sessions

A session on a resource a rule covers may not use a channel a moderator cannot watch. These are refused before the session starts:

- file transfer (`scp`, `sftp`, `rsync`), with `file transfer is not allowed in this session`;
- port forwarding (`ssh -L`, `ssh -R`) and datagrams, with `port forwarding is not allowed in this session`;
- other commands (`ssh host command`) and sessions of a kind the rule does not moderate, with `moderation required: only moderated interactive sessions are allowed on this resource`;
- [agent](/agents/) sessions, with `moderation required: agent sessions are not allowed on moderated resources`.

In a PostgreSQL session `COPY` fails with `werbot: COPY is not allowed in this session` and the session goes on. MySQL replication and Redis `SYNC` and `PSYNC` stay refused as in every session.

## Gateways

Moderated sessions open only on gateway instances that run the module. A pool without one refuses them with `Gateway pool is missing a required module, contact your administrator`; a pool that mixes `werbot-server gateway` and `werbot-server-ee gateway` instances shows as degraded ([mixed pools](/enterprise/#mixed-gateway-pools)). How the gateway holds, pauses and ends sessions: [gateways](/gateway/#enterprise-modules). When the gateway cannot reach the server to ask about a session, the session is refused with `moderation unavailable, try again later`.

Metrics of the gateways: `werbot_ee_moderation_sessions{state}` (`waiting`, `running`, `paused`) and `werbot_ee_moderation_report_errors_total` (moderation events the gateway could not store for the server).

## Audit

| Event | When |
| --- | --- |
| `moderation_rule.create`, `moderation_rule.update`, `moderation_rule.delete` | A rule changed (`name`, `kinds`, `min_moderators`). |
| `session.moderation.join`, `session.moderation.leave` | A moderator joined or left a session, or joined a request (`waiting`). |
| `session.moderation.pause`, `session.moderation.resume` | A moderator paused or resumed it; `auto` when the gateway did, after the last moderator left. |
| `session.moderation.terminate` | A moderator ended it. |
| `session.moderation.timeout` | The join or pause timeout ended it (`phase`). |

## Limits

- MongoDB and Elasticsearch sessions are moderated, but a bulk export there is not blocked.
- A PostgreSQL client that leaves while it waits keeps its session waiting until the join timeout.
- A session's maximum duration keeps counting while it waits or is paused; its idle timeout does not.

## License

Without the feature the pages and the API refuse, and sessions run without moderation. After the license expires, moderation keeps working and the rules can still be deleted, but not created or changed until a new license is uploaded.
