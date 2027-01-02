---
title: LDAP and Active Directory
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise signs users in with the login and password of an LDAP directory: Active Directory, Samba AD or OpenLDAP. It needs a [license](/enterprise/license/) with the feature `ldap`. Directory users share the sign-in rules of OpenID Connect: [linking and new members](/sso/#provisioning-and-linking), the [claims mapping](/sso/#claims-mapping) and the cookie session.

The login page shows **Sign in with {name}** for each enabled directory after the email step, when the organization of the directory verified the domain of the address or is the only organization ([Sign-in by email address](/sso/#sign-in-by-email-address)). With several organizations, a member whose address is outside the verified domains gets the form only when, already signed in, the member switches into an organization that requires single sign-on. The button opens a form for the directory login and password. Werbot then:

1. connects over TLS and binds with the service account,
2. searches the user base DN with the user filter and needs exactly one entry,
3. binds as that entry with the typed password,
4. reads the email, the name and the groups of the entry.

A user who has a second factor in Werbot passes the same second step as after a password login ([second factor](/mfa/)). Werbot never stores, logs or audits the typed password.

## Add the directory in Werbot

Open **People, Single sign-on**, tab **LDAP** (owners change directories and are asked for their second factor again if they have one; admins see them read only) and press **New provider**:

| Field | What to enter |
| --- | --- |
| **Name** | The text of the login button: **Sign in with {name}**. |
| **Server URL** | `ldaps://host:636`, or `ldap://host:389` with **Use StartTLS**. Plain LDAP is refused: `ldap: TLS required`. |
| **CA certificates (PEM)** | The CA of the directory's certificate, at most 256 KiB. Empty uses the system roots. |
| **Bind DN**, **Bind password** | The service account that searches for users. It needs read access to the users and groups only. |
| **User base DN** | Where the users are, for example `CN=Users,DC=corp,DC=example` or `ou=people,dc=example,dc=org`. |
| **User filter** | Finds the entry of a sign-in name; must contain `{login}`. **Active Directory** and **OpenLDAP** fill in a preset. |
| **Group base DN**, **Resolve nested groups** | See [groups](#groups). |
| **Enabled** | Off hides the button. |
| **Create a member on first sign-in** | A user whose email matches no member becomes a new member. In a cloud only under a [verified domain](/sso/#verified-domains). |
| **Claim mapping** | Rules from groups to teams and roles. |

The presets:

| Directory | User filter |
| --- | --- |
| Active Directory, Samba AD | `(&(objectClass=user)(sAMAccountName={login}))` |
| OpenLDAP | `(&(objectClass=inetOrgPerson)(uid={login}))` |

Werbot escapes the typed login before it puts it into `{login}`, so a login cannot change the filter. A filter that does not parse is refused when you save.

The bind password is stored encrypted and never shown again. Leave it empty to keep it; a new server URL or bind DN needs it again, so the stored password never goes to another server.

**Test connection** connects, binds with the service account and reads the user base DN. It answers `service bind and user base DN ok`, or the step that failed and the host, never the password.

## TLS

- TLS 1.2 or newer, with the certificate checked against **CA certificates** or the system roots and the host name of the URL.
- A certificate Werbot does not trust fails before any bind: the service password never reaches an untrusted server.
- One call to the directory, the connection included, takes at most 10 seconds.
- Werbot keeps no connection open: each sign-in and each check connects anew.

## Email, name and the link

- **Email**: the attribute `mail`. Werbot treats it as verified: the first sign-in links the user to the member with that email. Without `mail` only a user already linked can sign in.
- **Name**: `displayName` or `cn`.
- **Link**: Werbot remembers the entry by a stable ID: `objectGUID` in Active Directory, `entryUUID` in OpenLDAP, else the lower-cased DN. With `objectGUID` or `entryUUID`, a renamed or moved entry keeps its link.

## Groups

The groups of a user are the DNs in its `memberOf` attribute, for example `CN=ops,CN=Users,DC=corp,DC=example`. The claim mapping of a directory uses only the claim `groups`, and its patterns match these DNs.

**Resolve nested groups** (Active Directory and Samba AD) also gives the groups that contain the user's groups, found under **Group base DN** with the Active Directory matching rule `LDAP_MATCHING_RULE_IN_CHAIN`. OpenLDAP has no such rule: leave it off there. `memberOf` in OpenLDAP needs the `memberof` overlay.

## Recheck

The job `idp.recheck` looks up every linked directory user about once an hour (every 10 minutes, users not checked for 50 minutes):

| Result | What Werbot does |
| --- | --- |
| The entry is found, enabled and still matches the **User filter** of the directory | Syncs the teams and the role from the current groups (audit `idp.recheck.sync` when anything changed). |
| The entry no longer matches the **User filter** (for example the user left the access group) | The same as a gone entry: sessions end. |
| The entry is gone from the user base DN | Ends the user's web sessions, revokes the CLI sessions with the reason `idp` (audit `idp.recheck.revoke`). |
| Active Directory: the account is disabled (`ACCOUNTDISABLE` in `userAccountControl`) | The same: sessions end. A disabled account also cannot sign in. |
| The directory is unreachable, refuses the service bind or TLS, or the user base DN is missing | Nothing changes; the user is checked again 50 minutes later. |
| The answer cannot be applied because other work holds the locks of the member | Werbot tries up to 3 times. After that nothing has changed, and the next run checks the user again. |

A disabled user can therefore keep access for up to about an hour. To end it at once, lock the user ([locks](/jit/#locks)) or remove the member.

## When the directory is down

Sign-in through the directory fails with `identity provider unavailable: unavailable`. Running web and CLI sessions stay, password login and other identity providers keep working, and no recheck revokes anything until the directory answers again ([failure modes](/failure-modes/)).

## Sign-in errors

The core adds a suffix with the error code to each message; the web UI shows its own text per code, an API client sees the full message.

| Message | Meaning |
| --- | --- |
| `invalid credentials: unauthenticated` | Wrong login or password, no entry or more than one entry for the login, or a disabled account. The answer is the same in every case. |
| `identity provider unavailable: unavailable` | The directory did not answer, or TLS or the service bind failed. |
| `no linked account: permission denied` | The user is not linked, no member has the email, and **Create a member on first sign-in** is off. |
| `the domain is not verified by the organization, verify it or invite the person: permission denied` | Only in a cloud: the user would be a new member, and the domain of the email is not [verified](/sso/#verified-domains). |
| `identity provider not found: not found` | The directory is disabled, deleted or not licensed. |
| `too many requests` | More than 100 sign-in attempts a minute from one address, or more than 10 for one login from one address. |

## License

- Without the feature `ldap`, the directory has no button and sign-in through it answers `identity provider not found: not found`; `idp.recheck` skips its users and revokes nothing. Settings and links stay in the database.
- After the [grace period](/enterprise/license/#states), sign-in and the recheck keep working. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. A directory can be turned off (**Turn off**) or deleted until a renewed license is uploaded.
