# Organizations

One installation can hold several organizations. Each has its own members, resources, gateways, policies, identity providers, settings and audit log, and PostgreSQL keeps their rows apart ([database-roles.md](database-roles.md)). A person has one account, with one email address and password, and a role in every organization they belong to.

A session works in one organization. A password login opens the organization the user joined first, among those where the membership is not disabled and the password is allowed: an organization that [requires SSO](sso.md#requiring-sso) takes it only from owners. Sign-in through an identity provider is described in [sso.md](sso.md), the login of the CLI in [cli.md](cli.md).

`AuthService/SwitchOrganization` (`{"orgId": "…"}`) opens another of the user's organizations in the same browser, for example one they just created or joined. `AuthService/ListMyOrganizations` lists them. The browser gets a new session there and the current one ends. Open terminals, database connections and other sessions through a gateway go on. The switch needs no password, but it is refused with

- `organization requires sso`, if the organization lets the user's role sign in only through its identity provider: sign in with it;
- `mfa required`, if the user has a second factor and the session has not passed one: confirm it, then switch;
- `sign in again to open another organization`, if an identity provider opened the session and its organization has not verified the domain of the user's email: sign in another way, or have the domain verified and sign in again;
- `membership disabled`, if the user's membership there is disabled: an owner or admin of that organization can reactivate it, an owner's only an owner.

A CLI token stays in the organization it was issued for; `werbot login --org` and `werbot org switch` open another one ([cli.md](cli.md#organizations)).

## Web UI

- **Login page.** It asks for the email first and then offers what [`StartLogin`](sso.md#sign-in-by-email-address) answers for it: the password field, a button for each identity provider, or both. **Use another email** goes back to the first step. When the organization requires SSO, only the buttons show, with the link **Owner? Sign in with your password**. With one organization the buttons also appear after the email step, no longer on the first one.
- **Organization switcher.** The profile menu lists the user's organizations and marks the current one; choosing another one switches to it. It is hidden for a user with one organization who may not create another. **Create organization** shows when `org_creation` allows it and opens the new organization. An organization that requires SSO sends the browser to its identity provider, and a missing fresh second factor opens the step-up dialog first. After a switch the other tabs of the browser reload.
- **Instance.** Instance admins get the section **Instance**: **Organizations** (list and create), **Settings** (`org_creation`), **Audit log** (the events of the installation), **Users** (delete an account) and, in Enterprise, **License**. A user without the flag who opens these pages is sent to the start page.
- **Email domains.** **Organization, Security, Email domains** (`/settings/domains`) adds, verifies and deletes the organization's [verified domains](sso.md#verified-domains) and shows the TXT record of each.

Organization creation dates and the checked and missing-since days of domains are calendar days in the time zone of the browser, as is the date filter of the audit log. The audit log and the **Added** column of Email domains show how long ago. License dates are UTC days.

## Instance admins

An instance admin runs the installation: its organizations and settings, user accounts and the license ([enterprise.md](enterprise.md)). This is a flag on the user account, separate from the roles owner, admin and member.

Two more things come with the flag. An instance admin who is also an owner or admin of the current organization sees and rotates the OAuth signing key of the installation ([ssh-ca.md](ssh-ca.md#rotation)). And the mails about an expiring license or an exceeded limit go to the instance admins who can sign in; if there is none, to the owners of every organization.

Who is an instance admin:

- On a new installation, the user who completes the setup, in the web UI or [on the server](#set-up-on-the-server).
- After an upgrade from a release without instance admins, every enabled owner of the organization, if the installation has exactly one. With several organizations nobody gets the flag, and you set it [with SQL](#make-a-user-an-instance-admin).
- Nobody else. A member who becomes an owner later is no instance admin, and neither is the owner of a new organization.

An instance admin signs in like everybody else and needs a membership in some organization for it. Without an enabled membership the account cannot sign in, and the flag alone does not help.

### What an instance admin sees

For every organization: its id, name, state, creation date, the number of members (disabled ones included) and the number of people [active](usage.md#who-is-active) in it on the last 30 UTC days. Only people who were members when they acted count, so an instance admin who invites the owner of a new organization is not one of them.

The flag opens nothing inside an organization: no members, resources, sessions, recordings, settings or audit log. To work there, the instance admin needs a membership like any other user. An agent run token never has the rights of an instance admin.

### Make a user an instance admin

There is no API for this. Run it in the database as the user of `WERBOT_DATABASE_URL`. The second statement switches to `werbot_system`, the role that may change every account ([database-roles.md](database-roles.md#roles)).

```sql
BEGIN;
SET LOCAL ROLE werbot_system;
UPDATE users SET instance_admin = true WHERE lower(email) = 'alice@example.com';
COMMIT;
```

The answer must be `UPDATE 1`. The change applies from the user's next request. Set `false` to take the flag back.

Keep two instance admins. The account of the last one cannot be deleted (`last instance admin`), but an owner or admin can still remove that person from the organization (only an owner removes an owner), and an identity provider can disable the membership. If no instance admin can sign in any more, run the same SQL for a user with an enabled membership.

The flag has no effect in a [restricted session](#accounts-shared-by-several-organizations). If an instance admin gets only such sessions, an owner or admin of that organization verifies the domain of the person's email ([sso.md](sso.md#verified-domains)), or, when the person has a password, turns [`sso_enforced`](sso.md#requiring-sso) off. The person then signs in again.

An organization can be deleted only while another one has an owner who is not disabled; otherwise the answer is `this organization cannot be deleted: no other organization that is not being deleted has an active owner`. A suspended organization counts as another one. One that is being deleted does not, nor does one whose owner has not accepted the invitation yet.

## Set up on the server

The first setup in the web UI works once. An installation that was set up and has no account left, for example after changes in the database, does not open it again: the login page says that the operator has to set it up. Run this on the server:

```sh
werbot-server setup --email olga@example.com --login olga --name Olga --organization Acme
```

With the compose files: `docker compose exec werbot /werbot-server setup …`. The Enterprise binary is `werbot-ee`.

- **Who can run it.** Whoever has the configuration of the server: the command reads the same `WERBOT_*` variables and works in the database.
- **Password.** The command asks for it twice without showing it, or reads one line from standard input (`docker compose exec -T` with a pipe). It never is an argument or a variable. The rules are those of the setup page.
- **Result.** The account is an instance admin and the owner of a new organization, as after the first setup, and signs in on the login page. `instance.setup` is in the [audit log](#audit) of the installation.
- **Refusal.** While there is an account, the command answers `the installation has an account`. If that account cannot manage the installation, [set the flag with SQL](#make-a-user-an-instance-admin).
- **New installation.** After the first start or `werbot-server migrate` the command works there too, instead of the setup page, which is closed afterwards.

It creates a new organization and does not bring back those that remain. The new instance admin sees them under **Instance, Organizations** and can suspend, resume or delete them, but is no member of them: their resources, sessions, recordings and audit log stay closed. People get into an active organization that remains in these ways only, also while nobody has an account:

- an invitation that was sent before, until it expires;
- an identity provider of that organization with [**Create a member on first sign-in**](sso.md#provisioning-and-linking): somebody whose email has no account yet becomes a member;
- SCIM (Enterprise), when the directory adds the person.

Through a provider or SCIM a person gets the role `member`, or `admin` when the [mapping](sso.md#claims-mapping) says so, never `owner`. An admin can invite more people, also the new instance admin. To get back in with the data of an organization, restore a backup from the time when it had an owner ([upgrading.md](upgrading.md#backup)).

## Create an organization

An instance admin creates an organization for somebody else with `InstanceService/CreateOrganization` (`{"name": "Globex", "ownerEmail": "hank@example.com"}`). The owner gets an invitation by email and becomes the owner on accepting it. Until then the organization has no members. The instance admin does not join it. The invitation lives 7 days. If it expires or went to a wrong address, no API invites another owner into that organization or deletes it: create the organization again. The empty one stays in the list.

`OrganizationService/CreateOrganization` (`{"name": "Globex"}`) creates an organization owned by the caller. The setting `org_creation` decides who may call it:

| `org_creation` | Who creates organizations of their own |
| --- | --- |
| `admins` (default) | Instance admins. Others get `organization creation is restricted to instance admins`. |
| `users` | Every signed-in user, at most 5 organizations an hour; then `too many organizations created, try again later`. Instance admins have no limit. |

An instance admin changes it with `InstanceService/UpdateInstanceSettings` (`{"settings": {"orgCreation": "users"}, "updateMask": "orgCreation"}`).

Before you create a second organization, check the accounts of the existing one. SSH keys and second factors added while there was one organization stay valid in every organization the person joins later. An account that an organization's identity provider created for an address under another organization's domain has no password and cannot get one, so the person signs in only through that provider. The organization that verified the domain takes the person in only by an invitation accepted from such a session; its SCIM (Enterprise) answers `409`. When the organization needs the address, an instance admin deletes the account and the organization provisions the person again.

## Accounts shared by several organizations

An account belongs to the installation, and each organization of the person works with the same account. An organization's identity provider therefore speaks for the account only where its organization verified the domain of the user's email ([verified domains](sso.md#verified-domains)). A session that such a provider opens without that domain, while the installation has another organization, is **restricted** to its organization:

- It has no rights of an instance admin, cannot switch (`sign in again to open another organization`) and cannot create an organization. `ListMyOrganizations` returns only its organization with `restricted` true; the switcher shows a note instead of the list. CLI logins approved in it are restricted too.
- It cannot change the account when the person belongs to another organization or is an instance admin: the profile and the email, the password, account deletion, SSH keys and second factors answer `this sign-in cannot change an account shared with another organization`.
- An SSH key it adds signs in to its organization only; **Profile, SSH keys** shows it as **Only <organization>**. To use the key elsewhere, delete it and add it again from a session that is not restricted.
- Second factors stay with the account: a factor added in one organization opens nothing in another, but every password sign-in asks for it ([Lost factors](mfa.md#lost-factors)).

Ways out, for the person or the organization:

- Verify the domain of the person's email in that organization, then sign in again. Domains of public email services, such as `gmail.com`, cannot be verified.
- Sign in with the password, where the person has one. A person without a password cannot get one: a password reset sends nothing to an account without a password ([sso.md](sso.md#no-password-for-idp-users)).
- When the organization requires a second factor and the person has none, the restricted session cannot enroll one. Verify the domain, turn `require_mfa` off, or end the person's membership in the other organization. For an instance admin the last way does not help, because the account of an instance admin counts as shared in any case: another owner turns `require_mfa` off, or you take the flag back [with SQL](#make-a-user-an-instance-admin).

An instance admin who is an admin or member, not an owner, of an organization that [requires SSO](sso.md#requiring-sso) and has not verified the domain of that person's email gets only restricted sessions there, so no rights of an instance admin. Verify the domain, or keep instance admins owners: owners keep the password.

Sessions keep what they were opened with. A domain that loses its verification ends no session; the next sign-in follows the new state. A browser session ends 7 days after its last use, so remove the member to end one at once.

## Delete a user account

`InstanceService/DeleteUser` (`{"email": "bob@example.com"}`) deletes the account with its memberships in every organization, the AI agents the user sponsors and their runs, SSH keys, second factors, identity provider links, and browser and CLI sessions. The next API request with one of those sessions is refused. It cannot be undone. The call is refused with

- `sole owner of an organization`, if the user is the only enabled owner of one: make somebody else an owner first;
- `last instance admin`, if no other instance admin can sign in with those rights: a restricted session has none.

Two things outlast the account:

- **Open connections through a gateway.** The gateway closes them when it next checks the session against the members of the organization ([gateway.md](gateway.md#channel-checks)). To cut access at once, an owner or admin of each organization locks the user first ([jit.md](jit.md#locks)).
- **Pending invitations** to the address. Whoever receives one can still accept it with a new account.

## Second factor

`InstanceService/CreateOrganization`, `UpdateInstanceSettings` and `DeleteUser` need a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions) when the instance admin has one or their organization requires it.

## Audit

Events of the installation belong to no organization. Only instance admins read them, with `InstanceService/ListInstanceAudit`. Audit sinks belong to an organization and do not export them ([audit-export.md](audit-export.md)).

| Event | When |
| --- | --- |
| `instance.org.create` | An organization was created, by an instance admin or by a user for themselves; data has `org_id` and `name`. |
| `instance.setup` | An operator [set the installation up on the server](#set-up-on-the-server); the target is the account, data has `email`, and `org_id` and `name` of its organization. |
| `instance.settings.update` | The installation settings changed; data has `org_creation`. |
| `instance.user.delete` | An instance admin deleted an account; data has `email`. |
| `license.set`, `license.delete` | The license was uploaded or removed. |
| `auth.password_reset_request`, `auth.password_reset` | A user without any membership reset the password. |

The organizations see their side in their own audit log: `organization.create` when a user created it for themselves, `member.invite` for the invited owner, and `member.remove` with the reason `account_deleted` when an account was deleted. The actor of that `member.remove` is the system; the instance admin is named only in the event of the installation. An organization also records `auth.login` with the method `switch` when a user switches into it, and `org_domain.add`, `org_domain.verify`, `org_domain.delete` and `org_domain.unverify` with the `domain`. The system writes `org_domain.unverify` with the `reason` `txt_missing` (no record) or `dns_unavailable` (no answer from DNS).
