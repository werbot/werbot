# Organizations of an MSP

A managed service provider (MSP) that looks after several customers can give each of them an organization of its own under the organization of the MSP. The MSP creates the organization, invites its first owner, can lower some of its limits, and can ask to enter it for a short time. The customer keeps the organization: its members, resources, policies, journals and decisions.

Below, "parent" is the organization of the MSP and "child" is an organization that the MSP created. Creating, inviting, setting a quota, entering and the usage report are in Werbot Enterprise, with the feature `msp` in the license and, in the cloud, in the plan of the parent. How the MSP uses them is in the guide [MSP](https://docs.werbot.com/enterprise/msp/). What holds for a child is a part of the core and also works in Community.

## Parent and child

There is one level: a child cannot have children (`child organization cannot have children`), and a parent cannot be a child. A child gets its parent when the MSP creates it. After that nobody can move it to another parent, only whoever runs the server can [detach it](#detach-a-child), and an organization that exists already cannot become a child.

A child is an ordinary organization in everything else. It has its own members, sign-in, keys, recordings and settings, and PostgreSQL keeps its rows apart from those of the parent. In the cloud it has its own plan and its own subscription.

Without entering, the owners and admins of the parent see of a child:

- its name, state and creation date;
- whether it has an owner, and its setting [**MSP access**](#who-lets-the-msp-in);
- the quotas that are set, and how many people and agents were active.

They see no members, resources, sessions, recordings, settings or journals.

## Create a child

An owner or admin of the parent gives the name of the child and the email address of its first owner. The child is made at once, and the owner gets an [invitation](organizations.md#create-an-organization) that is valid for 7 days. The person who creates the child does not become a member of it. Without email delivery (`WERBOT_SMTP_HOST` empty) the invitation reaches nobody ([configuration.md](configuration.md#email)).

Invite the customer as the first owner. An employee of the MSP who is an owner of the child can let colleagues in, change every setting and keep all of that until another owner removes them.

A parent can create at most 20 children per clock hour; then the answer is `too many organizations created, try again later`. The invitation counts in the [limits for invitations](organizations.md#names-and-invitations) of the parent, and so does each repeated one. A creation that those limits refuse still counts as one of the 20.

The plan of the parent can limit how many children it has at the same time (`child_organizations`). Every child takes a place, also a suspended one, until its data is deleted for good. The next creation is refused with `plan limit reached: child_organizations: this limit ends after the first payment, which can take up to a day to arrive`. It sends no letter and does not count as one of the 20. Without a source of plans, as on your own installation, there is no such limit.

The setting `org_creation` does not apply here. With `msp` in the license of your own installation, an owner or admin of **any** top level organization can create children, also when `org_creation` is `admins`.

**On your own installation, verify the email domain of the parent before you create the first child.** That child is the second organization of the installation, and this changes how the people of the parent sign in. While the parent has not [verified the domain](sso.md#verified-domains) of a person's email, the login page does not offer its identity providers for that address, and an instance admin who signs in through one cannot manage the installation ([restricted sessions](organizations.md#accounts-shared-by-several-organizations)). When no instance admin could manage the installation any more, the child is not created: `with a second organization no instance admin could manage the installation`. Verify the domain of an instance admin's email, or whoever runs the server [makes somebody with a password an instance admin](organizations.md#make-a-user-an-instance-admin). Only instance admins are checked: other people can still lose their way in. Passwords and open sessions work as before, so an owner or admin who is signed in can still verify the domain. When no owner can sign in any more, whoever runs the server [invites one](organizations.md#invite-an-owner-on-the-server).

### Invite the first owner again

If the invitation expired or the address was wrong, an owner or admin of the parent invites the first owner again, to the same address or another one. All earlier links of the child stop working. This is possible only while the child is active and has no member. When somebody has joined, the answer is `organization already has members`, and the child invites its people itself. When no owner of a child can sign in any more, whoever runs the server [invites one there](organizations.md#invite-an-owner-on-the-server).

## Quotas

A quota is a limit that the parent sets for one child. It counts as the [limit of a plan](usage.md#limits) does:

| Quota | What it limits |
| --- | --- |
| `active_humans` | Active people |
| `active_agents` | Active agents |
| `gateway_pools` | Gateway pools |
| `relay_connections` | Sessions over relayed SSH connections |

Any other limit is refused with `limit not settable: <limit>`. The parent can set neither how long the child keeps its journals and recordings nor where the recordings are stored.

- The smaller of the plan and the quota applies, so a quota can only lower a limit. It applies without a plan too, so also on your own installation.
- A quota below the present use ends and removes nothing. It refuses what is new, with `plan limit reached: <limit>`.
- 0 allows nothing new. The first owner can still accept the invitation.
- While the [plan of the child is unknown](failure-modes.md#the-source-of-plans-is-down), neither the plan nor the quota is applied.

The child sees the resulting limits under **Organization, Usage**. Its owners cannot change or remove a quota, also when the child pays for a larger plan. They ask the MSP.

### Remove a quota

An owner or admin of the parent removes a quota. This also works while the plan of the parent is frozen or lacks `msp`, and after the license has expired. It does not work while the parent is suspended, nor for a child that waits for its deletion.

When the license is gone, or a new one has no `msp`, the quotas still apply and no method removes them. Run this in the database as the user of `WERBOT_DATABASE_URL`, with the id of the child, which an instance admin finds under **Instance, Organizations**:

```sql
BEGIN;
SET LOCAL ROLE werbot_system;
DELETE FROM org_limit WHERE org_id = '<organization id>' AND "limit" = 'active_humans';
COMMIT;
```

The answer must be `DELETE 1`. Leave out the condition on `"limit"` to remove every quota of the child. The next check already counts without the quota, on every replica and without a restart. No event is written, so note who did it and why.

## Who lets the MSP in

An owner or admin of the parent gets into a child through a [support access](support-access.md) of the child, with the role Admin, for 15 minutes to 4 hours. There is no other way in without an invitation. **MSP access**, under **Organization, Security, Support access** of the child, says who decides:

| MSP access | What happens |
| --- | --- |
| **Approval** (`approval`, the default) | The entry is a request. It waits up to 12 hours, and an owner of the child approves or denies it. |
| **Standing** (`standing`) | The access starts at once, without an owner. Every enabled owner gets an email. |

Only an owner of the child changes the setting, with a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) if they have one or the child requires it. It can be changed while the child is suspended or its plan is frozen. `standing` lets in every owner and admin of the parent, also those whom the parent names later or who get the role from its identity provider. They then open recordings and live sessions without a decision of an owner too, and these can show a password that was on the screen.

While the access runs, every member of the child sees the banner `MSP access by <name> of <MSP> is active until <time>.`, and **Members** shows the person as `MSP until <time>`. An owner of the child can revoke it at any time. After an owner has revoked or denied an entry, `standing` does not apply for 24 hours: each entry of anybody from the parent waits for an approval. An access that ran out, or that the MSP ended itself, does not count for this. A denial of an MSP request does not stop [emergency access](support-access.md#emergency-access) of the installation.

A change from `standing` to `approval` does not end an access that runs. It goes on until its end, at most 4 hours, unless an owner revokes it. With `standing`, an entry needs an owner who gets the email ([below](#before-you-enter)).

## What an MSP admin can do after entering

**Entering is for looking into a problem and giving advice. It is not enough to run the child.** The same [list of methods](support-access.md#methods-and-paths) applies as to support of the installation, with `approval` and with `standing`.

An MSP admin who has entered **can**

- see resources, members, policies, settings, gateways, sessions and the audit log, without the [text and addresses that support does not see](support-access.md#what-support-does-not-see);
- check what the policies decide for a person and a resource;
- test connections that the child has set up;
- watch session recordings and live sessions;
- connect to a resource, in the web terminal or over SSH, only after a person of the child has given them access to it, by a binding with their name or by approving their access request. This ends with the entry, so the next one needs it again.

They **cannot**

- see the passwords, keys and other secrets that Werbot stores, the text of commands and queries of other people outside a recording, or the full address of audit sinks and MCP servers;
- add or change a resource, a login, a gateway or a join token;
- invite, disable or remove a person, or change a role or a team;
- change a policy, a binding, a lock or a setting;
- create a key or an agent, or use the CLI, a [web application](apps.md), a [cloud console](idp-consoles.md) or a [cluster](kubernetes.md) of the child;
- end a session of somebody else, approve a request, delete or export anything.

### Daily work

For daily work an owner or admin of the child [invites](organizations.md) the technician of the MSP as an ordinary member or admin. The technician then has the rights of that role until the child takes them away, and works there without entering. Know this before you choose it:

- The technician takes a place under `active_humans` of each child and counts as [active](usage.md#who-is-active) there.
- A child that [requires SSO](sso.md#requiring-sso) lets an ordinary member or admin sign in only through its own identity provider, so the technician needs an account there.
- When the technician leaves the MSP, the membership has to be ended in every child. Removing or disabling the person in the parent does not touch the children.
- **Remove the technician and do not only disable them.** A person with a disabled membership in any organization cannot enter another one. A child that disables a technician so closes the entry to all other children for that person too, and ends an access of theirs that runs elsewhere.
- A member of a child, also a disabled one, cannot enter it: `already a member of the organization`.

## Before you enter

The person who enters

- is an owner or admin of the parent and is signed in to the parent;
- has a second factor of their own in Werbot (authenticator app or passkey). A second factor at the identity provider does not count;
- has no disabled membership in any organization;
- gives a reason of 10 to 1000 characters.

One person can send at most 5 entries per clock hour to one child, refused ones included; then the answer is `too many support requests`. The person has one open request there at a time. Opening the child after that works only in the browser and needs a second factor passed within the last 5 minutes.

The request can also be sent to the API with the token of a CLI session (`werbot.ee.v1.MSPService/EnterChild`). The [second factor](mfa.md#fresh-mfa-for-admin-actions) must then be one of this CLI session within the last 5 minutes. The token stays in the parent and opens nothing in the child, also while an access runs. An agent token cannot enter.

An entry with `standing` starts only when the installation can send email (`WERBOT_SMTP_HOST`) and the child has an enabled owner. Without email it is refused with `email delivery is not configured`, without such an owner with `no enabled owner to notify`. An entry that waits for an approval works without email, but then no owner gets one: ask an owner to open **Organization, Security, Support access**.

### Sign-in through the identity provider of the parent

A session that the identity provider of the parent opened can create children and set quotas. It cannot enter a child while the parent has not [verified the domain](sso.md#verified-domains) of the person's email, because such a session [works in its own organization only](organizations.md#accounts-shared-by-several-organizations). There are two ways out:

- the parent verifies the domain, and the person signs in again;
- the person signs in with a Werbot password and a second factor, where the parent allows passwords. An owner who has such a password can always do that, an admin only while the parent does not [require SSO](sso.md#requiring-sso). An account that an identity provider created has no password and cannot ask for one ([sso.md](sso.md#no-password-for-idp-users)): verify the domain for these people.

Single sign-on that the child requires does not apply to an entry.

## When an access ends

An access ends at its time, when an owner of the child revokes it, when the MSP admin ends it, or when the child is deleted or [detached](#detach-a-child). It also ends at once when the person

- is no longer an owner or admin of an organization in which they were one, also when the identity provider or SCIM changed the role;
- is disabled in or removed from an organization of their own, or signed out by one;
- loses the right of an instance admin, if they have it;
- has the account deleted.

A request of somebody who is no longer an owner or admin of the parent cannot be approved: `requester is no longer an admin of the parent organization`. What happens to open sessions is under [When access ends](support-access.md#when-access-ends).

## What is in which journal

| Event | Journal | When |
| --- | --- | --- |
| `support_access.*` | Child | A request, its decision, the start and the end of an entry, as for [support](support-access.md#the-audit-log). For an entry of the MSP the data has `mode` (`approval` or `standing`), `msp_parent_org_id` and `msp_parent_org_name`. |
| `org_limit.set` | Child | The parent set or removed a quota: `limit`, `value` (empty after a removal), `msp_parent_org_id`, `msp_parent_org_name`. |
| `member.invite` | Child | The first owner was invited, or invited again. |
| `settings.update` | Child | An owner changed **MSP access**, with the new value in `msp_access`. |
| `msp.child.create`, `msp.child.invite`, `msp.child.limit`, `msp.child.enter` | Parent | Who of the MSP created a child, invited its owner, changed a quota or asked to enter. `msp.child.enter` is written with the request: with `approval` in `mode` it does not say that an owner approved it or that anybody entered. |
| `organization.detach` | Child | Whoever runs the server [detached](#detach-a-child) the child: `msp_parent_org_id` and `msp_parent_org_name` of the former parent, and the quotas that went, in `limits`. |
| `msp.child.detach` | Parent | A child was detached: `child_id` and `name`. |
| `msp.report_key.rotate` | Parent | An owner made a new key for the signature of the usage report. |
| `instance.org.create` | Installation | A child was created, with `parent_id`. |
| `instance.org.detach` | Installation | A child was detached, with the former parent in `parent_id`. |
| `instance.support_access.*` | Installation | An entry was asked for or ended by the MSP, or ended because the child was detached, as for support. |

The [usage report](https://docs.werbot.com/enterprise/msp/#usage-report) of the MSP has the number of people and agents active in each child for whole UTC days of the last 400 days, without today. A child whose data is being deleted or is gone is not in it, and neither is one that was detached, so the MSP downloads the report before that.

What an MSP admin does during an entry is in the journal of the child, marked with `data.support_request_id`. It does not count as [use](usage.md#who-is-active) of the child and takes no place in its plan.

## Delete a child or a parent

The parent cannot delete a child. An owner of the child [deletes it](organizations.md#suspend-delete-and-restore-an-organization), or an instance admin, who is also the one to delete a child whose first owner never came.

A parent cannot be deleted while it has a child: `organization has child organizations`. A child that waits for its deletion still counts, until its data is removed. That takes at least 30 days, and longer while a legal hold or a retention keeps its data. So the order is: delete every child, wait for the end of the purges, delete the parent. A child that wants to stay is [detached](#detach-a-child) instead, which takes effect at once. In the cloud [cancel the subscription of the parent first](https://docs.werbot.com/cloud/billing/#leave-as-an-msp), or it goes on being charged all that time.

## Detach a child

A customer who leaves the MSP keeps the organization: whoever runs the server takes it out from under the parent, after an owner of the child has asked for it. In the cloud that is the operator of the cloud. There is no button and no API for it.

```sh
werbot-server detach-organization <id>
werbot-server detach-organization --yes <id>
```

The first command changes nothing: it names the organization and its MSP, or says why it is refused, and ends with an error. Compare both names with the request of the customer, then run it with `--yes`.

With the compose files: `docker compose exec werbot /werbot-server detach-organization <id>`. The Enterprise binary is `werbot-server-ee`. An instance admin finds the id under **Instance, Organizations**. With `--yes` the command prints the names of both organizations and the quotas that it removed.

**Before you run it with `--yes`, the MSP downloads its [usage report](https://docs.werbot.com/enterprise/msp/#usage-report).** The child leaves the report at once, also for the days before, and the MSP then has no numbers for its last invoice.

What happens, all together or not at all:

- The child has no parent any more. The MSP does not see it, cannot set a quota and cannot enter.
- An access of the MSP that runs ends, and an entry that waits expires, with the reason `msp_detached`. Support of the installation is not touched.
- The quotas of the MSP go, so the limits of the child's own plan apply. **MSP access** is on **Approval** again.
- Everything else stays: people, resources, recordings, policies and, in the cloud, the plan and the subscription. **People of the MSP who are ordinary members or owners of the child stay too.** An owner of the child removes them.
- In the cloud the child counts among the 3 organizations on Free of its owner again. An owner who has more keeps them all, but creates or restores no other one on Free.

It is refused

- when the organization has no parent (`organization has no parent`);
- when it has no enabled owner, who alone could decide for it afterwards (`organization has no enabled owner`; one of the MSP's people who is an owner counts, so make sure that the customer has an owner of their own): [invite one](organizations.md#invite-an-owner-on-the-server) first, and run the command when they have accepted;
- while the organization is blocked, waits for its deletion or is being purged. Resume or restore it first. A suspended one can be detached and stays suspended.

No command brings the parent back. The values of the removed quotas are in the event `organization.detach`.

## When the parent loses `msp`

The children stay as they are, with their plans and data, and the quotas go on. Creating a child, inviting its owner, setting a quota, entering and the usage report are closed. The parent can still list its children and [remove a quota](#remove-a-quota). An access that runs goes on until its end, at most 4 hours, and an owner of the child can still approve a request that waits.

The same is closed while the plan of the parent is frozen or its license has expired, except that lists and the report can be read. A suspended parent can only read. In these states too, an access that runs goes on until its end, and an owner of the child can approve a request that waits.

A parent that an instance admin [blocks](failure-modes.md#a-blocked-organization) loses its accesses at once: those that run end and the requests that wait expire, both with the reason `msp_blocked` in the audit log of the child. They do not come back when the parent is active again.

None of this suspends, blocks or freezes a child.

While a child itself is blocked, the parent can neither enter it nor change its quotas. The child stays in the list and in the usage report.

A parent without `msp` still cannot be deleted while it has children.

## Limits

- In a parent organization that enforces SSO and has not verified the domain of its people, only an owner who signs in with a password can enter a child organization.
- A customer who leaves the MSP cannot take the child out from under the parent alone: whoever runs the server [detaches it](#detach-a-child). Until then the parent sees its name, state and numbers and can set quotas. The owner can keep the MSP out: set **MSP access** to `approval`, deny its requests and remove its people from the members.
- An access that runs outlives a change to `approval` and the loss of `msp`, by at most 4 hours.
- [Limits of support access](support-access.md#limits), such as those of a gateway without its link to the server, apply to an entry too.
