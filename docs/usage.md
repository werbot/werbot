# Usage and plan limits

Werbot records which people and agents are active in each organization. Where an organization has a plan with limits, Werbot also refuses new members, agents, gateway pools and relayed SSH connections once a limit is full, and can shorten how long it keeps the organization's data. Owners and admins see the numbers in **Settings, Usage** (`/settings/usage`).

Plans come from a module ([sdk.md](sdk.md#organizations-grants-plans-limits)). `werbot-server` includes no source of plans. `werbot-server-ee` includes one for [Werbot Cloud](https://docs.werbot.com/cloud/plans/), which acts only with the feature `cloud` in the license. The license of a self-hosted installation does not have it, so there are [no limits](#without-plans), except the quotas that an [MSP](msp.md#quotas) sets for the organizations of its customers.

## Who is active

A person is active on a UTC day when Werbot writes an audit event in the organization with that person as the actor, and the person is a member of it. A login, a CLI login, the start of a session, a settings change, an access request and an approval all count. Looking at pages and lists writes no audit event.

An agent is active on a day when a run of it starts, or when a run does something that Werbot audits, such as opening a session or asking for access. A run counts its agent and not the sponsor. Acts of the person count the person: giving consent to an agent, and starting a run under a new name, which creates the agent.

These count nobody:

- events that Werbot records for itself or for a gateway, such as the end of a session;
- a failed second factor, a password reset request and the reset itself;
- an action by somebody who is not a member, such as an instance admin inviting the first owner of another organization, or, in the child, an [MSP](msp.md) setting a quota;
- what a person with [support access](support-access.md) does; they take no place in the plan either.

A session that stays open counts on the day it starts. It does not make later days active by itself.

## The usage page and the API

The page shows the people and agents active in the last 30, 90 or 365 days, the plan limits, and a list with the last day each one was active. `UsageService/GetUsage` takes any period of UTC days up to 400, both ends included; without a start it covers the 30 days that end on the last day. Owners and admins may call it, agent tokens may not. A person who left the organization and a deleted agent have no name in the list.

The daily `usage.prune` job deletes days older than 400. Legal holds do not cover these activity marks: they are not audit events.

## Limits

| Limit | What takes a place | What a full limit refuses |
| --- | --- | --- |
| `active_humans` | people active in the last 30 days, and enabled members who joined or were enabled again in them | a new invitation, accepting one, the first login through an identity provider that creates a member, creating a member through SCIM (also with `active: false`), enabling a disabled member |
| `active_agents` | agents active in the last 30 days, and agents created in them that are not frozen | creating an agent (web UI, `werbot agent`, consent), unfreezing one |
| `gateway_pools` | every pool of the organization, the pool `local` included | creating a pool |
| `relay_connections` | sessions of any kind opened over a relayed SSH connection (web terminals do not count), and the connections a replica is [relaying](gateway.md#relay) | a new relayed SSH connection |
| `own_storage` | nothing | at 0: setting or changing an own recording bucket ([below](#own-recording-bucket)); from 1 on nothing |
| `child_organizations` | every [child organization](msp.md) of the organization, also a suspended one and one that waits for its deletion, until its data is deleted for good | creating a child organization |
| `audit_retention_days`, `recording_retention_days` | nothing | nothing; they [shorten retention](#retention-by-plan) |

Where an [MSP](msp.md#quotas) set a quota for the organization, the smaller of the plan and the quota is the limit.

The window of 30 days is in UTC days, today included. A limit of 0 allows nothing new. A retention limit below 1 day is ignored, so a wrong value cannot delete data.

### Who takes a place

Somebody active in the last 30 days keeps a place for those 30 days, also after the member was disabled or removed, or the agent frozen or deleted. Removing somebody therefore does not free a place at once. Somebody who was not active in those days is different: disabling or removing such a member, or freezing or deleting such an agent, frees the place at once.

A member who joined or was enabled again and an agent created in the last 30 days take a place before they first act. Without this, any number of them could be added before the first one becomes active. The usage page counts only the active ones, so it can show 3 of 5 while a new invitation is refused: two members were created through SCIM and have not signed in yet. The warning banner also compares only active people and agents, so a refusal can come without a banner.

An invitation takes no place. Accepting it is checked again, so an invitation sent while there was room can be refused later.

Somebody who was active in the last 30 days is let in again although the limit is full: accepting an invitation, being provisioned again through SCIM, or being enabled. Sending that person a new invitation is still refused, because Werbot checks an invitation before it knows who will accept it.

A member who is enabled again takes a place at once, also one who joined more than 30 days ago and was not active. Unfreezing an agent that was created more than 30 days ago and was not active takes no place until the agent acts. It is refused at a full limit, but several unfreezes in a row while there is room can take the organization over the limit.

An organization always gets its first owner: the setup, creating an organization, and accepting an owner invitation while the organization has no enabled owner are not refused.

### What a full limit never does

A limit never ends or blocks existing access. Members sign in, sessions and runs of existing agents start, open connections go on, approvals are decided, and nobody is removed. The same holds when a plan lowers a limit below what exists.

The refusal reads `plan limit reached: <limit>` (`FailedPrecondition`; SCIM answers `403` with this text). For `child_organizations` it goes on with `: this limit ends after the first payment, which can take up to a day to arrive`, and **Settings, Usage** does not list this limit. At a full `active_agents` limit, creating an agent with a name already in use answers with the limit and not with "already exists". A Shared Signals `account-enabled` event over the limit is refused for good, pushed or polled: the transmitter gets a normal answer, the audit log has `ssf.event` with the result `rejected`, and the member stays disabled. Enable the member by hand once there is a place.

When the count cannot be read, the creation is refused too. When the plan itself is unknown, limits are not applied ([failure-modes.md](failure-modes.md#plans-of-organizations)).

### Relayed connections

The limit is checked when a relayed connection opens, against two numbers: the organization's open sessions of any kind over relayed SSH connections (web terminals do not count), counted in the database, and the connections this server replica is relaying. The open is refused when either has reached the limit. Sessions on a gateway [without a link](failure-modes.md#a-gateway-without-a-link-to-the-server) count again once it is back.

Every session takes a place, also each of several sessions over one shared connection, so sharing a connection (`ControlMaster`) saves no places. Ten parallel `ssh_exec` calls of one agent fill a limit of 10. A session opened over a connection that is already there is not checked; it counts for the next open. An idle connection takes a place only on its own replica, so with several replicas the limit can be exceeded. The refused open gets `429`, and `werbot` prints `plan limit reached: relay connections of the organization`.

### Own recording bucket

`own_storage` says whether the organization may keep its new recordings in its own S3 bucket. Setting or changing the bucket at 0 is refused with `plan limit reached: own_storage`. The settings can always be removed.

When a plan lowers the limit to 0 while a bucket is set, the settings stay. New recordings go to the storage of the installation. Recordings that began in the bucket go on there and are read from it. With the limit back at 1, new recordings go to the bucket again.

## Retention by plan

`audit_retention_days` and `recording_retention_days` can only shorten. The organization keeps data for the shorter of the plan's value and the setting: `WERBOT_AUDIT_RETENTION` of the installation for audit and query events, the organization's recording retention (**Settings → General → Session recordings**) for recordings.

A plan that shortens retention makes the next daily run delete the organization's older data. Deleted data cannot be restored.

- Audit and query events: `audit.retention` deletes this organization's events by whole UTC days, the oldest first. Other organizations are not touched. A sink that had not received them gets `export.gap` ([audit-export.md](audit-export.md#retention)).
- Recordings: `recording.retention` counts from the end of the session, or from the finish of the recording when that came later. A recording with a later `retain_until`, set by a WORM rule, stays until then.
- Legal holds always win. A held recording stays, and events from the start of a hold's window on stay until the hold is released, also events after the window ends, as long as the organization still has events from the window.
- Nothing is deleted because of a plan unless the source of plans answers at that moment ([failure-modes.md](failure-modes.md#plans-of-organizations)).
- AI summaries, risk texts, policy drafts and the daily token usage (Enterprise) follow the same value as audit events: `ai.retention` deletes older ones once a day. It does not look at legal holds, and it waits while the organization is pending deletion. The compliance report shows that value, not the setting of the installation.

## Without plans

Without plans every organization has every licensed feature and no limits. Only a child of an MSP can have some: the [quotas](msp.md#quotas) of its parent apply without a plan too. The usage page shows who was active, and the plan limits table reads **Unlimited** in every row, or **Included** for the own recording bucket. Retention follows the settings alone.

The user and agent limits of a license are a different thing: they never refuse anything ([enterprise.md](enterprise.md#usage-and-limits)). The purge of a deleted organization deletes its activity marks with the rest ([organization-data.md](organization-data.md#delete-the-organization)), so the count of the license can fall then. A person who is also active elsewhere still counts once.
