# Organizations

One installation can hold several organizations. Each has its own members, resources, gateways, policies, identity providers, settings and audit log, and PostgreSQL keeps their rows apart ([database-roles.md](database-roles.md)). A person has one account, with one email address and password, and a role in every organization they belong to.

A session works in one organization. A password login opens the organization the user joined first, among those where the membership is not disabled. Sign-in through an identity provider is described in [sso.md](sso.md), the login of the CLI in [cli.md](cli.md).

`AuthService/SwitchOrganization` (`{"orgId": "…"}`) opens another of the user's organizations in the same browser, for example one they just created or joined. `AuthService/ListMyOrganizations` lists them. The browser gets a new session there and the current one ends. Open terminals, database connections and other sessions through a gateway go on. The switch needs no password, but it is refused with

- `organization requires sso`, if the organization lets the user's role sign in only through its identity provider: sign in with it;
- `mfa required`, if the user has a second factor and the session has not passed one: confirm it, then switch;
- `sign in again to open another organization`, if an identity provider opened the session and its organization has not verified the domain of the user's email: sign in another way, or have the domain verified and sign in again;
- `membership disabled`, if the user's membership there is disabled: an owner or admin of that organization can reactivate it, an owner's only an owner.

A CLI token stays in the organization it was issued for.

## Instance admins

An instance admin runs the installation: its organizations and settings, user accounts and the license ([enterprise.md](enterprise.md)). This is a flag on the user account, separate from the roles owner, admin and member.

Two more things come with the flag. An instance admin who is also an owner or admin of the current organization sees and rotates the OAuth signing key of the installation ([ssh-ca.md](ssh-ca.md#rotation)). And the mails about an expiring license or an exceeded limit go to the instance admins who can sign in; if there is none, to the owners of every organization.

Who is an instance admin:

- On a new installation, the user who completes the setup.
- After an upgrade from a release without instance admins, every enabled owner of the organization, if the installation has exactly one. With several organizations nobody gets the flag, and you set it [with SQL](#make-a-user-an-instance-admin).
- Nobody else. A member who becomes an owner later is no instance admin, and neither is the owner of a new organization.

An instance admin signs in like everybody else and needs a membership in some organization for it. Without an enabled membership the account cannot sign in, and the flag alone does not help.

### What an instance admin sees

For every organization: its id, name, state, creation date, the number of members (disabled ones included) and the number of users with an audit event in it during the last 30 days. An invitation sent by the instance admin is such an event, so a new organization can show one active user and no members.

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

## Create an organization

An instance admin creates an organization for somebody else with `InstanceService/CreateOrganization` (`{"name": "Globex", "ownerEmail": "hank@example.com"}`). The owner gets an invitation by email and becomes the owner on accepting it. Until then the organization has no members. The instance admin does not join it.

`OrganizationService/CreateOrganization` (`{"name": "Globex"}`) creates an organization owned by the caller. The setting `org_creation` decides who may call it:

| `org_creation` | Who creates organizations of their own |
| --- | --- |
| `admins` (default) | Instance admins. Others get `organization creation is restricted to instance admins`. |
| `users` | Every signed-in user, at most 5 organizations an hour; then `too many organizations created, try again later`. Instance admins have no limit. |

An instance admin changes it with `InstanceService/UpdateInstanceSettings` (`{"settings": {"orgCreation": "users"}, "updateMask": "orgCreation"}`).

## Delete a user account

`InstanceService/DeleteUser` (`{"email": "bob@example.com"}`) deletes the account with its memberships in every organization, the AI agents the user sponsors and their runs, SSH keys, second factors, identity provider links, and browser and CLI sessions. The next API request with one of those sessions is refused. It cannot be undone. The call is refused with

- `sole owner of an organization`, if the user is the only enabled owner of one: make somebody else an owner first;
- `last instance admin`, if no other instance admin can sign in.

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
| `instance.settings.update` | The installation settings changed; data has `org_creation`. |
| `instance.user.delete` | An instance admin deleted an account; data has `email`. |
| `license.set`, `license.delete` | The license was uploaded or removed. |
| `auth.password_reset_request`, `auth.password_reset` | A user without any membership reset the password. |

The organizations see their side in their own audit log: `organization.create` when a user created it for themselves, `member.invite` for the invited owner, and `member.remove` with the reason `account_deleted` when an account was deleted. The actor of that `member.remove` is the system; the instance admin is named only in the event of the installation.
