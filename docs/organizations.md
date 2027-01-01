# Organizations

One installation can hold several organizations. Each has its own members, resources, gateways, policies, identity providers, settings and audit log, and PostgreSQL keeps their rows apart ([database-roles.md](database-roles.md)). A person has one account, with one email address and password, and a role in every organization they belong to.

A session works in one organization. A password login opens the organization the user joined first, among those where the membership is not disabled and the password is allowed: an organization that [requires SSO](sso.md#requiring-sso) takes it only from owners. Sign-in through an identity provider is described in [sso.md](sso.md), the login of the CLI in [cli.md](cli.md).

`AuthService/SwitchOrganization` (`{"orgId": "…"}`) opens another of the user's organizations in the same browser, for example one they just created or joined. `AuthService/ListMyOrganizations` lists them. The browser gets a new session there and the current one ends. Open terminals, database connections and other sessions through a gateway go on. The switch needs no password, but it is refused with

- `organization requires sso`, if the organization lets the user's role sign in only through its identity provider: sign in with it;
- `mfa required`, if the user has a second factor and the session has not passed one: confirm it, then switch;
- `sign in again to open another organization`, if an identity provider opened the session and its organization has not verified the domain of the user's email: sign in another way, or have the domain verified and sign in again;
- `membership disabled`, if the user's membership there is disabled: an owner or admin of that organization can reactivate it, an owner's only an owner;
- `too many requests`, after 30 switches of the user within a minute: wait a minute;
- `busy, try again later`, as any sign-in ([When the account is busy](sso.md#when-the-account-is-busy)).

A switch into a [support access](support-access.md) always needs a second factor passed within the last 5 minutes, and starts only from an organization of one's own.

A CLI token stays in the organization it was issued for; `werbot login --org` and `werbot org switch` open another one ([cli.md](cli.md#organizations)).

## Web UI

- **Login page.** It asks for the email first and then offers what [`StartLogin`](sso.md#sign-in-by-email-address) answers for it: the password field, a button for each identity provider, or both. **Use another email** goes back to the first step. When the organization requires SSO, only the buttons show, with the link **Sign in with a password**. It opens the password field for everybody. The password works for an owner, and for whoever belongs to another organization that allows passwords; anybody else is told that the password is wrong or that the organization takes only its identity provider. With one organization the buttons also appear after the email step, no longer on the first one.
- **Organization switcher.** The profile menu lists the user's organizations and marks the current one; choosing another one switches to it. It is hidden for a user with one organization who may not create another. **Create organization** shows when `org_creation` allows it and opens the new organization. An organization that requires SSO sends the browser to its identity provider, and a missing fresh second factor opens the step-up dialog first. After a switch the other tabs of the browser reload.
- **Instance.** Instance admins get the section **Instance**: **Organizations** (list with the parent of each [child of an MSP](msp.md), create, suspend, block, resume and delete), **Settings** (`org_creation`), **Audit log** (the events of the installation), **Users** (the instance admins, delete an account), **My support requests** ([support access](support-access.md#my-support-requests)) and, in Enterprise, **License**. A user without the flag who opens these pages is sent to the start page.
- **Email domains.** **Organization, Security, Email domains** (`/settings/domains`) adds, verifies and deletes the organization's [verified domains](sso.md#verified-domains) and shows the TXT record of each.
- **Support access.** **Organization, Security, Support access** (`/settings/support-access`) is where owners answer [support requests](support-access.md) and, in a child of an MSP, choose [how the MSP enters](msp.md#who-lets-the-msp-in).

Organization creation dates and the checked and missing-since days of domains are calendar days in the time zone of the browser, as is the date filter of the audit log. The audit log and the **Added** column of Email domains show how long ago. License dates are UTC days.

## Instance admins

An instance admin runs the installation: its organizations and settings, user accounts and the license ([enterprise.md](enterprise.md)). This is a flag on the user account, separate from the roles owner, admin and member.

The flag also lets the person ask for [support access](support-access.md) to an organization. Two more things come with it. An instance admin who is also an owner or admin of the current organization sees and rotates the OAuth signing key of the installation ([ssh-ca.md](ssh-ca.md#rotation)). And the mails about an expiring license or an exceeded limit go to the instance admins who can sign in; if there is none, to the owners of every organization.

Who is an instance admin:

- On a new installation, the user who completes the setup, in the web UI or [on the server](#set-up-on-the-server).
- After an upgrade from a release without instance admins, every enabled owner of the organization, if the installation has exactly one. With several organizations nobody gets the flag, and you set it [with SQL](#make-a-user-an-instance-admin).
- Nobody else. A member who becomes an owner later is no instance admin, and neither is the owner of a new organization.

An instance admin signs in like everybody else and needs a membership in some organization for it. Without an enabled membership the account cannot sign in, and the flag alone does not help.

### What an instance admin sees

For every organization: its id, name, state, creation date, its parent if an [MSP](msp.md) created it, the number of members (disabled ones included) and the number of people [active](usage.md#who-is-active) in it on the last 30 UTC days. Only people who were members when they acted count, so an instance admin who invites the owner of a new organization is not one of them.

The flag opens nothing inside an organization: no members, resources, sessions, recordings, settings or audit log. To work there, the instance admin needs a membership like any other user, or a [support access](support-access.md), which ends by itself. An agent run token never has the rights of an instance admin.

### Make a user an instance admin

No method of the API gives the right. Run this in the database as the user of `WERBOT_DATABASE_URL`. The second statement switches to `werbot_system`, the role that may change every account ([database-roles.md](database-roles.md#roles)).

```sql
BEGIN;
SET LOCAL ROLE werbot_system;
UPDATE users SET instance_admin = true WHERE lower(email) = 'alice@example.com';
COMMIT;
```

The answer must be `UPDATE 1`. The change applies from the user's next request. Set `false` to take the flag back. Take it away [in the web UI or over the API](#take-the-right-away) where you can: only these check for the last one and write an event.

Keep two instance admins. The account of the last one cannot be deleted (`last instance admin`), but an owner or admin can still remove that person from the organization (only an owner removes an owner), and an identity provider can disable the membership. If no instance admin can sign in any more, run the same SQL for a user with an enabled membership.

The flag has no effect in a [restricted session](#accounts-shared-by-several-organizations). If an instance admin gets only such sessions, an owner or admin of that organization verifies the domain of the person's email ([sso.md](sso.md#verified-domains)), or, when the person has a password, turns [`sso_enforced`](sso.md#requiring-sso) off. The person then signs in again.

### Take the right away

In the web UI, open **Instance, Users**. The card **Instance admins** lists them, and **Take the right away** on a row does it after you confirm, also for yourself. Each row has a mark:

- **Can manage**: the person could manage the installation without the other admins. That takes an enabled membership in an organization that is not being deleted, and there a sign-in with a password or through a provider. Where [single sign-on is required](sso.md#requiring-sso), only the password of an owner counts. A provider counts where the organization has [verified the domain](sso.md#verified-domains) of the person's email, or where it is the only organization of the installation. A [support access](support-access.md) does not count.
- **Cannot manage**: the person has the right and lacks one of these.

Over the API, `InstanceService/ListInstanceAdmins` lists the instance admins, the oldest account first. `canManage` is true for those who can sign in and use the right. `InstanceService/RemoveInstanceAdmin` (`{"userId": "…"}`) takes the right away, also from the caller. Both take a browser session, not a CLI token, and the second needs a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions).

- The last instance admin who can manage the installation keeps the right.
- What the right opened ends at once: the console at the next request, every [support access](support-access.md) of that person with its live sessions, and their support requests that wait.
- A change of the installation that they have already sent and that still waits is refused with `you are no longer an instance admin`.
- Their memberships and sign-ins stay.

Sign-ins of that person that go on wait behind the call, so it waits only for those that came before it. When others keep the account busy, the server tries again for up to 8 seconds in all. After that it answers `the right has not been taken away, try again later`, and nothing has changed.

### Offboard a person of support

1. Take the right of an instance admin away.
2. Then remove their memberships.

Staff who support customers should not be regular members of customer organizations. A technician of an MSP who works for a customer every day is different: [Daily work](msp.md#daily-work).

## Set up on the server

The first setup in the web UI works once. An installation that was set up and has no account left, for example after changes in the database, does not open it again: the login page says that the operator has to set it up. Run this on the server:

```sh
werbot-server setup --email olga@example.com --login olga --name Olga --organization Acme
```

With the compose files: `docker compose exec werbot /werbot-server setup …`. The Enterprise binary is `werbot-server-ee`.

- **Who can run it.** Whoever has the configuration of the server: the command reads the same `WERBOT_*` variables and works in the database.
- **Password.** The command asks for it twice without showing it, or reads one line from standard input (`docker compose exec -T` with a pipe). It never is an argument or a variable. The rules are those of the setup page.
- **Result.** The account is an instance admin and the owner of a new organization, as after the first setup, and signs in on the login page. `instance.setup` is in the [audit log](#audit) of the installation.
- **Refusal.** While there is an account, the command answers `the installation has an account`. If that account cannot manage the installation, [set the flag with SQL](#make-a-user-an-instance-admin).
- **New installation.** After the first start or `werbot-server migrate` the command works there too, instead of the setup page, which is closed afterwards.

It creates a new organization and does not bring back those that remain. The new instance admin sees them under **Instance, Organizations** and can suspend, block, resume or delete them, but is no member of them: their resources, sessions, recordings and audit log stay closed. People get into an active organization that remains in these ways only, also while nobody has an account:

- an invitation that was sent before, until it expires;
- the command [`invite-owner`](#invite-an-owner-on-the-server) on the server, while no owner can sign in;
- an identity provider of that organization with [**Create a member on first sign-in**](sso.md#provisioning-and-linking): somebody whose email has no account yet becomes a member;
- SCIM (Enterprise), when the directory adds the person.

Through a provider or SCIM a person gets the role `member`, or `admin` when the [mapping](sso.md#claims-mapping) says so, never `owner`. An admin can invite more people, also the new instance admin. To get back in with the data of an organization, restore a backup from the time when it had an owner ([steps](failure-modes.md#a-restored-backup-and-a-copy-of-the-database)).

## Invite an owner on the server

When no owner of an organization can sign in any more, for example because the plan lost the only identity provider or the directory disabled every owner, whoever runs the server invites a new one:

```sh
werbot-server invite-owner --organization <id> --email nina@example.com
```

With the compose files: `docker compose exec werbot /werbot-server invite-owner …`. The Enterprise binary is `werbot-server-ee`; use the one that runs the server, because its modules, license and plans decide which providers count. An instance admin finds the id under **Instance, Organizations**.

The command opens an organization of somebody else, so it has conditions. There is no flag to pass them, no API and no button. It is refused

- while an active owner can sign in: with a password, or through an enabled identity provider that counts ([The last provider](sso.md#the-last-provider)). An outage of the provider changes nothing, and when the server cannot tell, the command is refused too;
- while an active owner has an open session in the browser or the CLI: that owner can invite somebody;
- while the organization is suspended, blocked or being deleted. A frozen plan does not matter;
- when the server sends no emails (`email delivery is not configured`);
- for a member of the organization, and for the address of an account without a password, which could not accept.

What happens:

- The address gets an ordinary [invitation](#create-an-organization) as owner, valid for 7 days. A new person sets a password when they accept and signs in with it, also while the organization [requires SSO](sso.md#requiring-sso), which stays on. The invitation does not need a free place in the plan as long as no owner can sign in. It stays valid for its 7 days also when an owner can sign in again before that.
- Everybody who is an owner, also a disabled one, gets an email at once: who was invited, when and why. While the [installation waits for its confirmation](failure-modes.md#confirm-the-installation), these emails and the invitation wait in the queue, and the command says so. They stay owners, and nobody who was disabled is enabled.
- The audit log of the organization has `member.invite` by the system with `email`, `role`, `via` `werbot-server` and the `reason`: `owners_disabled`, `no_sign_in` (an owner is active but has no way to sign in) or `no_owner`.

The new owner sees the event in the audit log, and enables the others again or invites them.

## Create an organization

An instance admin creates an organization for somebody else with `InstanceService/CreateOrganization` (`{"name": "Globex", "ownerEmail": "hank@example.com"}`). The owner gets an invitation by email and becomes the owner on accepting it. Until then the organization has no members. The instance admin does not join it. The invitation names the instance admin; in the cloud it comes from "The operator of the server". It lives 7 days. If it expires or went to a wrong address, no API invites another owner into that organization, except into a [child of an MSP](msp.md#invite-the-first-owner-again): whoever runs the server [invites one there](#invite-an-owner-on-the-server), or you create the organization again and [delete](#suspend-delete-and-restore-an-organization) the empty one.

`OrganizationService/CreateOrganization` (`{"name": "Globex"}`) creates an organization owned by the caller. The setting `org_creation` decides who may call it:

| `org_creation` | Who creates organizations of their own |
| --- | --- |
| `admins` (default) | Instance admins. Others get `organization creation is restricted to instance admins`. |
| `users` | Every signed-in user, at most 5 organizations an hour; then `too many organizations created, try again later`. In the cloud a person who owns 3 organizations on Free cannot create another or [restore](#suspend-delete-and-restore-an-organization) a deleted one on Free: `free organization limit reached: move an organization to a paid plan or delete one`. A [child of an MSP](msp.md) does not count, and this limit does not stop its restore. Instance admins have neither limit. |

With the feature `msp` of Werbot Enterprise, owners and admins of a top level organization create organizations for their customers, whatever `org_creation` says: [Organizations of an MSP](msp.md#create-a-child).

An instance admin changes the setting with `InstanceService/UpdateInstanceSettings` (`{"settings": {"orgCreation": "users"}, "updateMask": "orgCreation"}`).

Before you create a second organization, check the accounts of the existing one and [verify its email domains](sso.md#verified-domains): without that the login page no longer offers its identity providers. The second organization is refused, whoever creates it, when no instance admin could manage the installation after it. The first [child of an MSP](msp.md#create-a-child) is a second organization too. SSH keys and second factors added while there was one organization stay valid in every organization the person joins later. An account that an organization's identity provider created for an address under another organization's domain has no password and cannot get one, so the person signs in only through that provider. The organization that verified the domain takes the person in only by an invitation accepted from such a session; its SCIM (Enterprise) answers `409`. When the organization needs the address, an instance admin deletes the account and the organization provisions the person again.

## Names and invitations

The name of a person and the name of an organization stand in letters to people who may know neither. A name has 1 to 128 characters and at least one of them is visible. Control characters, line breaks and characters that show nothing or turn the direction of the text are refused: `name contains invisible characters`. Accents, joined emoji and the joiners of Persian and Indian languages are fine. A name that comes from an identity provider or SCIM is not refused: Werbot removes such characters, and uses the login when nothing is left or, in the cloud, when the name contains a web address. Names that exist already stay as they are.

In the cloud, a name cannot contain a web address either: `name contains a web address`. An invitation from such a person or organization is refused. Your own installation, Community or Enterprise, has no such rule.

An organization sends at most 500 invitations an hour, or 10 on the plan Free. One mailbox gets at most 3 invitations an hour and 6 a day from all organizations together, and organizations on the plan Free have a count of their own. In the cloud, `alice@example.com` and `alice+work@example.com` are one mailbox, and so are the spellings of a Gmail address; on your own installation each address counts for itself. The answer names the time from which the next invitation is possible, and the UI shows it in your time zone. The first owner of a [child of an MSP](msp.md#create-a-child) counts for the parent. An instance admin who creates an organization for somebody, `invite-owner`, SCIM and sign-ins through an identity provider have no such limit. All limits are in [mfa.md](mfa.md#rate-limits).

## Accounts shared by several organizations

An account belongs to the installation, and each organization of the person works with the same account. An organization's identity provider therefore speaks for the account only where its organization verified the domain of the user's email ([verified domains](sso.md#verified-domains)). A session that such a provider opens without that domain, while the installation has another organization, is **restricted** to its organization:

- It has no rights of an instance admin, cannot switch (`sign in again to open another organization`) and cannot create an organization of its own. In the organization of an MSP it can create a [child](msp.md#sign-in-through-the-identity-provider-of-the-parent), but not enter one. `ListMyOrganizations` returns only its organization with `restricted` true; the switcher shows a note instead of the list. CLI logins approved in it are restricted too.
- It cannot change the account when the person belongs to another organization or is an instance admin: the profile and the email, the password, account deletion, SSH keys and second factors answer `this sign-in cannot change an account shared with another organization`.
- An SSH key it adds signs in to its organization only; **Profile, SSH keys** shows it as **Only <organization>**. To use the key elsewhere, delete it and add it again from a session that is not restricted.
- Second factors stay with the account: a factor added in one organization opens nothing in another, but every password sign-in asks for it ([Lost factors](mfa.md#lost-factors)).

Ways out, for the person or the organization:

- Verify the domain of the person's email in that organization, then sign in again. Domains of public email services, such as `gmail.com`, cannot be verified.
- Sign in with the password, where the person has one. A person without a password cannot ask for one: a password reset sends nothing to an account without a password ([sso.md](sso.md#no-password-for-idp-users), which has the one exception for owners).
- When the organization requires a second factor and the person has none, the restricted session cannot enroll one. Verify the domain, turn `require_mfa` off, or end the person's membership in the other organization. For an instance admin the last way does not help, because the account of an instance admin counts as shared in any case: another owner turns `require_mfa` off, or you take the flag back [with SQL](#make-a-user-an-instance-admin).

An instance admin who is an admin or member, not an owner, of an organization that [requires SSO](sso.md#requiring-sso) and has not verified the domain of that person's email gets only restricted sessions there, so no rights of an instance admin. Verify the domain, or keep instance admins owners: owners keep the password.

Sessions keep what they were opened with. A domain that loses its verification ends no session; the next sign-in follows the new state. A browser session ends 7 days after its last use, so remove the member to end one at once.

## Suspend, delete and restore an organization

| Who | Can | Where |
| --- | --- | --- |
| An owner | Delete the active organization; restore a deletion by an owner | **Organization, Organization data**; **Restore** in the banner at the top. `OrganizationService/DeleteOrganization` (`{"confirmName": "Acme"}`), `RestoreOrganization` |
| An instance admin | Suspend, block, resume, delete | **Instance, Organizations**, the menu of a row. `InstanceService/SuspendOrganization`, `ResumeOrganization`, `DeleteOrganization` (`{"orgId": "…"}`). To block, call `SuspendOrganization` with `"closeReading": true` |

An organization can be deleted only while another one has an owner who is not disabled; otherwise the answer is `this organization cannot be deleted: no other organization that is not being deleted has an active owner`. A suspended or blocked organization counts as another one. One that is being deleted does not, nor does one whose owner has not accepted the invitation yet.

First end the [support access](support-access.md), then delete. The deletion ends every support access that is left and the requests that wait; a restore does not bring them back.

All of these need a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions). A suspension, a block and a deletion sign everybody out of the organization at once. CLI sessions, agent profiles and MCP clients of the organization end, with the agent runs they opened. What works afterwards is in [failure-modes.md](failure-modes.md#an-organization-that-is-not-active).

**Suspend** takes an active organization. Members can sign in again and read what their role allows. Nobody can change anything, except that the owners still decide about [support access](support-access.md) and can turn its [emergency access](support-access.md#emergency-access) off or on and change [**MSP access**](msp.md#who-lets-the-msp-in), and no session runs. **Resume** makes it active again. A suspension does not stop the owner from reading and exporting the data of the organization.

**Block** takes an active or a suspended organization and closes reading too, for example when an organization is used for abuse. Members can still sign in, but they see only that the organization is blocked: nobody, not even an owner, reads, changes, exports or deletes anything in it. [What stays open](failure-modes.md#a-blocked-organization) is the own account and the way to another organization. The data stays, and a subscription goes on. **Resume** makes the organization active again, **Suspend** opens reading and the export only.

When a customer whose organization is blocked asks in writing for its data, choose **Suspend** for a time: an owner then signs in, starts an [export](organization-data.md#export) and downloads it. **Block** closes the organization again, also while a download runs. In the meantime every member can read what the role allows, and the audit sinks send what they held back.

**Delete** by an owner takes an active organization, and the name typed exactly. Then only owners can open it, to read, export or restore it. **Delete** by an instance admin takes an active, suspended or blocked one. No owner can restore that deletion, also when the instance admin is an owner: an instance admin does, with **Resume**. The deletion of a blocked organization opens reading and the export to its owners again until the purge, and its audit sinks send what they held back.

An owner restores a deletion that an owner asked for, and in a cloud one of an [idle organization](organization-data.md#idle-organizations-in-a-cloud). If that person is no longer an owner, or the account is gone, only an instance admin can. In the cloud an owner who already owns 3 organizations on Free cannot restore one on Free ([limit](#create-an-organization)), unless it is a child of an MSP. Restoring and resuming work until the purge begins. Nothing that ended comes back: people sign in again, MCP clients are connected again, agent runs are started again, and agent profiles are created again, which a frozen plan refuses.

The data is removed 30 days after the deletion at the earliest. The date is later when an S3 Object Lock keeps a recording in the storage of the installation longer: by a retention rule of Werbot Enterprise or by the default retention of the bucket. The recording retention in **Settings, Session recordings** of the organization does not move the date. Recordings in an own bucket do not either, and neither do exports. The [purge](organization-data.md#delete-the-organization) runs every hour.

A deletion, by an owner or by an instance admin, is refused with:

| Answer | What to do |
| --- | --- |
| `organization has child organizations` | Every [child](msp.md#delete-a-child-or-a-parent) has to be deleted and purged, or [detached](msp.md#detach-a-child), first. |
| `type the organization name to confirm` | Type the name as it is shown. |
| `organization has an active legal hold: release it in the Enterprise edition first, an expired license is enough` | Release the hold first. A suspended or blocked organization cannot release it: an instance admin resumes it first. In a Community build, see [below](#legal-holds-after-a-move-back-to-community). |
| `organization holds the installation signing key; rotate it to built-in keys first` | [Rotate the OAuth signing key](ssh-ca.md#rotation) to a built-in key. |
| `this organization cannot be deleted: no other organization that is not being deleted has an active owner` | Another organization needs an owner who is not disabled ([Instance admins](#instance-admins)). |
| `the last organization of an instance admin cannot be deleted: …` | An instance admin must be able to manage the installation from another organization. Verify the domain of the admin's email there, or make a member there an instance admin who signs in with a password. |
| `the legal holds cannot be read, try again later` | The server log names the cause. A module that keeps legal holds is asked over a second database connection while the organization is locked, so with a small [`pool_max_conns`](scaling.md) this can also happen when many calls wait at once. Nothing has changed then: try again. |
| `the retention of the recordings cannot be read, try again later` | Check that the access key of the recording storage has `s3:GetBucketObjectLockConfiguration`. The server log names the cause. |
| `the organization has not been deleted, try again later` | The server was busy and nothing has changed. End an open support access first, then repeat the deletion. |

### Legal holds after a move back to Community

A legal hold of Werbot Enterprise stays in the database when you move back to Community. While it is active:

- The deletion of its organization is refused and a purge waits.
- `recording.retention` deletes no recording of the organization. Which recordings the hold names only Enterprise knows, so Community keeps all of them.
- `audit.retention` keeps the months that overlap the window of the hold or have an event of it, for all organizations. The retention of a plan also keeps the events of the organization from the start of the window on ([audit-export.md](audit-export.md#retention)).

For this alone the core reads the table `ee_legal_hold`. If the table cannot be read, the deletion is refused with `the legal holds cannot be read, try again later`, both retentions delete nothing, and the server log names the table. The job `recording.retention` fails then, and `audit.retention` too when `WERBOT_AUDIT_RETENTION` is set. A table that was dropped or moved to another schema counts as no table, and then nothing is held.

Whoever placed the hold decides whether it may end. Ask that person first. Then release it in one of two ways.

- In the Enterprise build of the same version. An expired license is enough. A hold cannot be released in a suspended organization or in one that waits for its deletion, so resume or restore it first. Release the hold, wait until Werbot has turned off the S3 legal holds that it set, and go back to Community.
- With SQL, when you have no Enterprise build. Run this in the database as the user of `WERBOT_DATABASE_URL`, with the id of the organization in both places. Run it first without the `UPDATE` line: it lists the active holds and changes nothing.

```sql
BEGIN;
SET LOCAL ROLE werbot_system;
SELECT id, case_name, created_at FROM ee_legal_hold WHERE org_id = '<organization id>' AND released_at IS NULL;
UPDATE ee_legal_hold SET released_at = now() WHERE org_id = '<organization id>' AND released_at IS NULL;
COMMIT;
```

The script ends every active hold of that organization and changes nothing else. `released_by` stays empty and no event is written, so write down who decided it, when and why. The S3 legal holds stay on the objects. The purge cannot delete those objects and counts them in `objects_locked`. The owner of the bucket removes their legal holds ([Legal holds that stay](https://docs.werbot.com/enterprise/worm/#legal-holds-that-stay)). A purge that waited goes on at its next date, at most a day later. The daily retention then deletes what is due.

## Delete a user account

`InstanceService/DeleteUser` (`{"email": "bob@example.com"}`) deletes the account with its memberships in every organization, the AI agents the user sponsors and their runs, SSH keys, second factors, identity provider links, and browser and CLI sessions. The next API request with one of those sessions is refused. It cannot be undone.

If the person is an instance admin, first take that right away: this ends the [support access](support-access.md). Then delete the account. An organization keeps the support request with the name, without the email address.

The call is refused with

- `sole owner of an organization`, if the user is the only enabled owner of one: make somebody else an owner first;
- `no active owner could sign in after this`, if no other owner of an organization has a password or an enabled identity provider ([sso.md](sso.md#the-last-provider));
- `last instance admin`, if no other instance admin can sign in with those rights: a restricted session has none.

Two things outlast the account:

- **Open connections through a gateway.** The gateway closes them when it next checks the session against the members of the organization ([gateway.md](gateway.md#channel-checks)). To cut access at once, an owner or admin of each organization locks the user first ([jit.md](jit.md#locks)).
- **Pending invitations** to the address. Whoever receives one can still accept it with a new account.

## Second factor

`InstanceService/CreateOrganization`, `UpdateInstanceSettings`, `DeleteUser` and `RemoveInstanceAdmin` need a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) when the instance admin has one or their organization requires it.

## Audit

Events of the installation belong to no organization. Only instance admins read them, with `InstanceService/ListInstanceAudit`. Audit sinks belong to an organization and do not export them ([audit-export.md](audit-export.md)).

| Event | When |
| --- | --- |
| `instance.org.create` | An organization was created, by an instance admin, by a user for themselves or by an [MSP](msp.md); data has `org_id` and `name`, and `parent_id` for a child of an MSP. |
| `instance.org.suspend`, `.block`, `.resume`, `.delete` | An instance admin suspended, blocked, resumed or deleted an organization; data has `org_id` and `name`, and `purge_after` for a deletion. |
| `instance.org.detach` | An operator [detached a child from its MSP](msp.md#detach-a-child) on the server; data has `org_id`, `name` and `parent_id`, the former parent. |
| `instance.idle_count` | The first run of the job that [deletes idle organizations](organization-data.md#idle-organizations-in-a-cloud) in a cloud; data has `organizations`, how many it would warn, and `not_checked`. |
| `organization.purge_blocked` | A purge [waits](failure-modes.md#a-purge-that-waits); data has `org_id`, `name`, `reason` and `purge_started`; for `former_storage` also `stores`, for `module_hook` also `modules` and `waits_until`. |
| `organization.purge_hook_failed` | A module failed for seven days, so the purge goes on without it. |
| `organization.purge_storage_left` | An operator [gave up a former storage](failure-modes.md#a-former-storage). |
| `organization.purged` | A purge ended; data has `org_id`, `name`, `deleted_by` and `deleted_at` (the id of the account that asked for the deletion, and when it asked), `rows`, `objects`, `objects_locked`, `accounts`, `hooks_failed`, `modules_left`, `modules_left_complete` and `left`, the places where something stayed. |
| `instance.setup` | An operator [set the installation up on the server](#set-up-on-the-server); the target is the account, data has `email`, and `org_id` and `name` of its organization. |
| `installation.confirm` | An operator [confirmed the installation](failure-modes.md#confirm-the-installation) on the server; the actor is the instance admin named with `--by`, and data has `from` and `to`, the values before and after. |
| `instance.settings.update` | The installation settings changed; data has `org_creation`. |
| `instance.user.delete` | An instance admin deleted an account; data has `email`. |
| `instance.admin.remove` | An instance admin took the right of an instance admin away; data has `email`. |
| `instance.support_access.*` | Support or an [MSP](msp.md) asked for access, took a request back or ended its access, an email to an owner was not delivered, or the organization was deleted or [detached](msp.md#detach-a-child). The [other events](support-access.md#the-audit-log) are in the organization only. |
| `license.set`, `license.delete` | The license was uploaded or removed. |
| `auth.password_reset_request`, `auth.password_reset` | A user without any membership reset the password. |

The organizations see their side in their own audit log: `organization.create` when a user created it for themselves, `member.invite` for the invited owner (by the system when [the operator invited](#invite-an-owner-on-the-server) one, and in the cloud also when an instance admin created the organization), and `member.remove` with the reason `account_deleted` when an account was deleted. The actor of that `member.remove` is the system; the instance admin is named only in the event of the installation. Suspending, blocking, resuming, deleting and restoring write `organization.suspend`, `.block`, `.resume`, `.delete` and `.restore` there; the actor is the system when an instance admin did it, or when nobody used the organization: then `organization.delete` has `"by": "idle"`, and `organization.idle_notice` came before it ([idle organizations](organization-data.md#idle-organizations-in-a-cloud)). The system writes `organization.detach` when the operator [detached](msp.md#detach-a-child) the organization from its MSP. These events and what else such an act of an instance admin causes there have no client address: the event of the installation has it. In a cloud a new plan by the operator writes `cloud.plan.change` there, by the system, with `plan` and `from`. The system writes `auth.password_link` there when it mails an owner a link that sets a password, because no owner could sign in; the target is the owner. These events go with the organization when it is purged. An organization also records `auth.login` with the method `switch` when a user switches into it, and `org_domain.add`, `org_domain.verify`, `org_domain.delete` and `org_domain.unverify` with the `domain`. The system writes `org_domain.unverify` with the `reason` `txt_missing` (no record) or `dns_unavailable` (no answer from DNS). In a cloud the system also writes `member.create.deny` with the `method`, the `idp_id` and the `domain` when an identity provider or SCIM brings in a person outside the [verified domains](sso.md#provisioning-and-linking), at most 10 an hour for each method.
