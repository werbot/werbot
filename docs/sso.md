# Single sign-on (OpenID Connect)

Members sign in to the web UI with an identity provider (IdP) that speaks OpenID Connect: Keycloak, Okta, Google Workspace, Microsoft Entra ID and others. The IdP vouches for the user. Werbot keeps its own account, role, teams, sessions and audit log.

Only owners create, change and delete IdPs on **Settings, Single sign-on** (`/settings/sso`, `IdentityProviderService`): through an IdP it sets up, an admin could sign in as an owner. Admins see the IdPs read only; a change by an admin is refused with `permission_denied` (`internal/identity/oidclogin/rpc.go`). Every create, change and delete asks for a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions).

This page is about signing in to Werbot. The other direction, where an application behind Werbot signs people in with their Werbot account and Werbot is the IdP, is on [idp.md](idp.md). For the Google Cloud console and the Azure portal, where Werbot is a SAML IdP, it is on [idp-consoles.md](idp-consoles.md). The two directions work together: a person signs in to Werbot through your IdP, and to the application or the cloud through Werbot.

## Set up an IdP

1. In the IdP, create a confidential OIDC client (authorization code flow with PKCE).
2. Set the redirect URI to `<WERBOT_WEB_URL>/api/oidc/callback`, for example `https://werbot.example.com/api/oidc/callback`.
3. In Werbot, add an IdP with a name (1 to 63 characters), the issuer URL, the client id and the client secret. The secret is stored encrypted and never shown again. A change of the issuer or the client id needs the client secret again; an update without it is refused.
4. Enable it. The login page then shows a button with the name of the IdP.

The issuer is the URL whose `/.well-known/openid-configuration` the IdP serves.

| IdP | Issuer | Notes |
| --- | --- | --- |
| Keycloak | `https://<host>/realms/<realm>` | Tested (Keycloak 26, e2e). Client authentication on, standard flow on. Groups come from a group membership mapper on the client with the claim name `groups` (full group path off: `ops`; on: `/ops`); Keycloak has no `groups` scope. For the [hourly check](#hourly-check-and-cli-renewal) set the scopes to `openid email profile offline_access`, add `offline_access` to the client's optional client scopes and give users the realm role `offline_access` (it is in the realm's default roles unless removed). |
| Okta | `https://<org>.okta.com` (or a custom authorization server URL) | Not tested. App type Web, authorization code, refresh token grant on. Add a `groups` claim to the ID token (filter by regex or prefix). Okta knows the scopes `groups` and `offline_access`; add both for groups and the hourly check. |
| Google Workspace | `https://accounts.google.com` | Not tested. Keep the default scopes: Google lists only `openid`, `email` and `profile` in its discovery document. Google sends no group claim: use the `email` or `hd` claim in the mapping. Google sets `email_verified`. Google issues a refresh token only for `access_type=offline`, which Werbot does not send: Google users are [never rechecked](#no-refresh-token-no-check). |
| Microsoft Entra ID | `https://login.microsoftonline.com/<tenant>/v2.0` | Not tested. Entra ID does not send `email_verified`: its users are never linked or created (see [Linking](#provisioning-and-linking)). Group claims carry object ids and are set up in the app registration, not by a scope. Add `offline_access` for a refresh token. |

### Scopes

Default scopes: `openid email profile`. A list you set replaces the default and must contain `openid`. An IdP may refuse a scope it does not know: Keycloak answers `invalid_scope` and the login fails. Add only scopes the IdP lists. Add `offline_access` when the IdP issues a long-lived refresh token for it (see [Hourly check](#hourly-check-and-cli-renewal)).

### The issuer is admin input

The Werbot server fetches the issuer URL (discovery, token and userinfo endpoints). Only owners can set it. The issuer must use `https://`; `http://` is accepted only when `WERBOT_ENV=development`. The issuer URL may carry no query and no fragment.

The `id`, `name` and kind of an enabled IdP are public, before any sign-in: for everybody in an installation with one organization, for everybody who enters an address of a [verified domain](#verified-domains) in an installation with several.

### Issuer check

The callback compares the `iss` parameter of the IdP's answer with the issuer set in Werbot before it exchanges the code (RFC 9207). The two must be equal character by character. An answer with another issuer is refused: the browser returns to the login page with `Sign-in with the identity provider failed.`, no session is opened, and the server logs `oidc login failed` with the `idp_id` and the step `issuer`. An answer without `iss` is refused in the same way when the discovery document of the IdP has `authorization_response_iss_parameter_supported: true`. An IdP that neither sends `iss` nor advertises it works as before. In Keycloak, keep the client switch **Exclude Issuer From Authentication Response** off: with it on, Keycloak leaves `iss` out.

## Sign-in by email address

`AuthService/StartLogin` (`{"email": "bob@example.com"}`) answers how to sign in with an address. It picks the organization by the domain of the address:

1. the organization that [verified the domain](#verified-domains);
2. otherwise the only organization of the installation. With one organization, its IdPs need no domain;
3. otherwise none.

| Organization | Answer |
| --- | --- |
| It has enabled IdPs | The IdPs, by name, and the password. |
| It has enabled IdPs and [requires SSO](#requiring-sso) | The IdPs only. |
| It has none, or there is no such organization | The password only. |

The login page asks for the email first and shows this answer: a button for each IdP, the password field, or both ([Web UI](organizations.md#web-ui)).

The answer is the same whether or not the address has an account, and Werbot reads no account to give it. It does tell an outsider that some organization verified the domain, and the names of its IdPs. `StartLogin` counts in `login:ip:<ip>` (100 per minute) together with the login that follows, so a sign-in takes two.

A password opens a session in the organization the user joined first, among those where the membership is enabled and the password may be used.

`AuthService/ListIdentityProviders` answers without a session only in an installation with one organization. With a session it lists the IdPs of the current organization.

### Verified domains

An owner or admin proves that a domain belongs to the organization (`OrganizationService`, with a [fresh second factor](mfa.md#fresh-mfa-for-admin-actions)):

1. `AddDomain` (`{"domain": "example.com"}`) returns a token.
2. Publish the TXT record `_werbot-challenge.example.com` with the value `werbot-verify=<token>`.
3. `VerifyDomain` looks the record up.

In the web UI this is **Organization, Security, Email domains**: it shows the TXT record to publish, and the state of each domain: **Pending**, **Verified** with the day of the last check, or **Record missing** with the day the record was first missed and the day the verification ends.

Keep the record. Werbot looks it up once a day, and after 7 days without it the domain is no longer verified (audit event `org_domain.unverify`). A lookup without an answer from DNS counts as a miss too; the 7 days count from the first miss. Running sessions stay; the next sign-in follows the new state.

Several organizations may add the same domain, but only one can hold it verified. A verified domain does not cover its subdomains: add each one. Domains of public email services, such as `gmail.com`, are refused. An organization has at most 20 domains.

### Several organizations

An account belongs to the installation, and an IdP speaks for it only where its organization verified the domain of the user's email. With another organization in the installation, a session that an IdP opens without that domain is restricted to its organization: it cannot switch to another one, has no rights of an instance admin, and cannot change an account that another organization shares (profile, email, password, SSH keys, second factors). A person in two organizations who has no password and no verified domain therefore signs in to each organization through its own IdP and cannot change the account at all; a password reset does not help, because it skips accounts without a password ([below](#no-password-for-idp-users)). The way out is to verify the domain. What a restricted session can do, and the other ways out: [organizations.md](organizations.md#accounts-shared-by-several-organizations).

### Requiring SSO

With the setting `sso_enforced` (`SettingsService/UpdateSettings`) the members of an organization sign in to it only through its IdPs; a [support access](support-access.md) is opened without one. It can be turned on only while the organization has an enabled IdP.

- A password opens no session in the organization for an admin or a member: not on the login page, not with the second factor of a login that began before the change, and not by accepting an invitation. The login answers as for a wrong password, or opens another organization of the user that allows passwords.
- Turning it on ends the browser sessions of admins and members in the organization, also those opened through an IdP, except the session that made the change. CLI sessions run until they expire.
- **Owners keep the password.** When the IdP is down, or the last one was disabled or deleted, members cannot sign in. An owner signs in with the password and turns the setting off. Keep an owner with a password and a second factor. An owner who loses the role also loses the browser sessions in the organization.

With several organizations, a member whose address is outside the verified domains is not offered the IdP. Give such a member the direct link: `<WERBOT_WEB_URL>/api/oidc/<idp_id>/start`, or `<WERBOT_WEB_URL>/api/sso/<kind>/<idp_id>/start` for a SAML [connector](#external-connectors-enterprise). An LDAP provider has no such link: with several organizations its form opens after the email step only for an address of a verified domain, or when a signed-in member switches into an organization that requires SSO.

### The last provider

People without a Werbot password cannot sign in once the last identity provider is gone and their sessions end. The web UI warns before you switch off or delete it.

An active owner must always be able to sign in. The server refuses a change that would take away the last way in (`no active owner could sign in after this`), and nothing changes:

- to switch off or delete an OIDC, SAML or LDAP provider;
- to change the role of an owner, to remove an owner, or to delete the account of an owner.

An owner can sign in with a password, also while SSO is required, or through an enabled provider of the organization that its plan has. A provider of another organization of that owner counts too when that organization verified the domain of the owner's email, because such a session can switch ([Several organizations](#several-organizations)); what changes later in that other organization, such as its provider, its domain or the membership there, is not checked. Disabled owners, [support access](support-access.md) and another organization that is being deleted do not count.

An LDAP provider counts only where the login page shows its form ([Requiring SSO](#requiring-sso)): while the organization is the only one of the installation, or has verified the domain of the email of an active owner. The server does not refuse to delete such a domain, to end its verification when the DNS record is gone, or, for the sake of owners, to create a second organization ([only instance admins count there](msp.md#create-a-child)). When that takes the last way in, whoever runs the server [invites a new owner](organizations.md#invite-an-owner-on-the-server).

The server does not ask whether a provider works. A new issuer, address or certificate is saved as you enter it: sign in through a changed or a new provider before you remove another one. Disabling an owner through SCIM, Shared Signals or a [recheck](#disabling-a-member) is not refused for this reason, because it ends the access of somebody who has left; only the last enabled owner stays enabled.

An owner whose account came from a provider cannot set a password on their own ([No password for IdP users](#no-password-for-idp-users)). Invite somebody who has no account yet as owner: they set a password when they accept. Or make a member who has a password an owner. Do this while the plan is active: a [frozen plan](failure-modes.md#a-frozen-plan) refuses new invitations and role changes, but SAML and LDAP providers can still be switched off or removed, except the last way in.

When no owner can sign in all the same, for example after a change of the plan or because the directory disabled every owner, whoever runs the server [invites a new owner](organizations.md#invite-an-owner-on-the-server).

## Claims mapping

The mapping (`claims_mapping` in the API) is a list of rules stored with the IdP. In the web UI, open it from the row menu of the IdP on **Settings, Single sign-on** (**Claim mapping**); the IdP drawer holds the connection fields only.

A mapping rule reads one claim of the ID token (the userinfo claims are merged over it) and gives a team or a role.

| Field | Meaning |
| --- | --- |
| `claim` | Claim name, for example `groups`, `email`, `hd`. |
| `regex` | Regular expression, anchored at both ends: `ops` matches only `ops`, not `devops`. A claim may be a string or a list of strings; one match is enough. A regex that does not compile matches nothing (the editor refuses it). |
| `team` (`team_id`) | The team the user belongs to when the rule matches. |
| `role` | `admin` or `member`. `owner` is never granted. |

A rule has exactly one of `team` and `role`. An IdP takes up to 50 rules.

Examples:

| Claim | Regex | Result |
| --- | --- | --- |
| `groups` | `/ops` | Member of team `ops` while the claim holds `/ops`. |
| `groups` | `/admins` | Role `admin`. |
| `groups` | `/eng/.*` | Team `engineering` for every subgroup of `/eng`. |
| `hd` | `example\.com` | Role `member`. |

Every login applies the rules:

- A team rule that matches adds the user to the team. A team rule that does not match removes the user from that team, also when someone added the user by hand. Teams without a rule are never changed.
- With role rules, the highest matching role wins (`admin` over `member`). When role rules exist and none matches, the role is `member`: a user who left the admin group loses `admin` at the next login.
- Without role rules the role stays as it is.
- An `owner` keeps the role; no rule changes it.
- A role or team change is audited with the login (`auth.login`, method `oidc`).

## Provisioning and linking

The callback links an IdP identity to a Werbot member in this order:

1. The identity (IdP and `sub`) is already linked: the linked member signs in.
2. The ID token has `email_verified: true` and the email matches a member of the organization: Werbot links them and signs the member in.
3. The IdP has `allow_signup` on (**Create a member on first sign-in**), the email is verified, no user of the installation has it and no other organization verified its domain: Werbot creates a member with the role `member` and a login made from the local part of the email. When that login is taken or reserved (`admin`, `administrator`, `root`), it gets a suffix: `admin-2`. A user of another organization joins by an invitation, or through SCIM (Enterprise).
4. Anything else: the login fails with `Sign-in with the identity provider failed.`

In a cloud, where every organization has a plan of its own, an identity provider (OIDC, SAML, LDAP) and SCIM bring in a new person only when the organization [verified the domain](#verified-domains) of the address. Every other address is refused, whether it has an account or not (`the domain is not verified by the organization`), and the audit log gets `member.create.deny`, at most 10 times an hour for each kind of provider. Members keep signing in with any address. Invite a person with another address, also somebody who was removed from the organization and comes back through SCIM.

Only a verified email links or creates an account. An IdP that omits the `email_verified` claim, such as Entra ID, never links by email and never provisions; users of such an IdP need an account that is linked another way, or a different IdP setup that returns the claim. A user already linked keeps signing in.

A member created by signup has no password (see [Passwords](#no-password-for-idp-users)).

With several organizations, an IdP login marks the user's email as proved only when its organization verified the domain of the address. Otherwise the address stays unproved until the person accepts an invitation, resets the password or follows the link of an email change. Marks set before the upgrade, or while the installation had one organization, stay. SCIM of an organization (Enterprise, `Identity.Provision`) links an existing user who is not yet its member only when the address is proved, or the user has neither a password nor a membership in another organization, and then only when the organization verified the domain, or the user belongs to no organization, is no instance admin and no other organization verified the domain. It creates a new user only when no other organization verified the domain. In every other case it answers `409` and writes nothing. A password reset proves the address. An account without a password that another organization's IdP signed up reaches the organization only by an invitation. When such an account holds an address the organization needs, an instance admin deletes the account and the organization provisions the person again.

## What the IdP decides, and what Werbot still asks

Werbot asks no second factor after an IdP login. MFA at the IdP is the IdP's job.

Some Werbot actions still ask for a Werbot factor (TOTP or a passkey) even for an SSO user, so such a user enrolls one under **Profile, MFA**:

- [admin actions](mfa.md#fresh-mfa-for-admin-actions) (fresh MFA);
- [MFA rules](mfa.md#mfa-rules) of SSH connections and web terminals;
- the organization setting `require_mfa` ([enrollment](mfa.md#requiring-mfa)).

## No password for IdP users

A user created by an IdP has no password. `Login` answers as for a wrong password, a password reset request sends nothing, and `ChangePassword` fails with `FailedPrecondition`. The only way in is the IdP. So disabling the user at the IdP cannot be bypassed with a password reset by email. There is one exception, for owners. When a module takes away what the identity providers of an organization need, such as with a smaller plan, and no active owner could sign in after that, Werbot mails each active owner with a proved address a link that sets a password once within 72 hours (`auth.password_link` in the audit log of the organization). The password belongs to the account: it works in every organization of the person where a password is allowed.

## Hourly check and CLI renewal

Werbot keeps the IdP refresh token of each linked user (sealed with the [key of the organization](organization-data.md#keys)). The job `idp.recheck` runs every 10 minutes and takes the links with a refresh token that were not checked for 50 minutes, those that wait longest first ([how many](#how-many-people-one-run-checks)). It marks each link as checked before it asks the IdP, so a link is asked by one caller at a time, and takes the mark back from those that it did not ask about:

- The IdP accepts the token: the check passes and a new refresh token, when issued, replaces the old one.
- The IdP answers `invalid_grant` (user disabled or deleted, session ended, token revoked): Werbot ends the cookie sessions of the user in the IdP's organization, revokes the CLI sessions there with the reason `idp`, drops the token and writes the audit event `idp.recheck.revoke`. A connection to a gateway from before that opens no new session. The support access of the user to other organizations ends too.
- The IdP is unreachable (network error, timeout, 5xx without the OAuth error `invalid_grant` in its body): nothing changes. Sessions stay, and the link is asked again 50 minutes later. An unreachable IdP does not hold back the links of other IdPs. When the IdP has issued a new refresh token and its answer is lost on the way, or cannot be stored, Werbot asks with the old one the next time: an IdP that accepts each token once then refuses it, and the user has to sign in again.
- The IdP refuses the token, but other work holds the locks of the user: Werbot tries up to 3 times. After that nothing has changed, and the next run asks about the link again.
- Werbot cannot open the stored token, because the data key of the organization is lost or cannot be read: the IdP is not asked and nothing changes. The log has `idp recheck: links` with the organization. [Restore the key](organization-data.md#restore-a-lost-key), or end the sessions yourself.

The same check runs when a CLI session renews its token ([cli.md](cli.md)) and refreshes only links not checked for 50 minutes. If the IdP refuses, the renewal fails and the sessions of the user are revoked. If the IdP is unreachable, the renewal goes on.

Worst case: a user disabled at the IdP keeps access for up to about 1 hour (the 50 minutes of the check interval plus the 10 minutes between job runs, and up to 5 minutes of the run itself), or until the next CLI renewal that finds the link stale. It can be about 2 hours for a user about whom the IdP gave no answer, and for all who were due when a server crashed in the middle of a run (a normal stop gives them back). While the [installation waits for its confirmation](failure-modes.md#a-restored-backup-and-a-copy-of-the-database), the job does not run, so it can take longer. Short-lived CLI certificates (1 hour) end the rest. To cut access at once, lock the user ([jit.md](jit.md#locks)). The check ends the sessions in the IdP's organization only: a session the user switched to another organization stays until that organization removes the member or the session expires.

### How many people one run checks

A run lasts up to 5 minutes and begins no new check in its last 45 seconds. It asks one IdP about up to 4 people at once, and about one person until the IdP has answered for the first time. All OIDC IdPs of an installation together get up to 16 requests at once. The directories (LDAP) have the same limits and their own 16, so neither waits for the other. The hour of the last section holds as long as one run is enough for all who are due:

| Time for one person | People of one IdP | People of all OIDC IdPs |
| --- | --- | --- |
| 0.1 s | 10,200 | 40,800 |
| 0.5 s | 2,040 | 8,160 |
| 1 s | 1,020 | 4,080 |
| 5 s | 204 | 816 |

The numbers are calculated: 255 seconds × 4 (or 16) requests ÷ the time for one person, which is the answer of the IdP and the work of Werbot after it. A disabled person takes longer than an active one, because their sessions end.

With more people, or an IdP that is slower, the check comes later than after an hour: those who are left are first in line 10 minutes later, and so on. A slow IdP does not take the time of the others: a free place goes to the IdP whose requests took the least time so far. An IdP that does not answer the first request, or 4 in a row, is left alone until the next run, for example when it limits the number of requests. One replica does the run, so more replicas do not make it faster.

### No refresh token, no check

Werbot checks only links that have a refresh token. When the IdP sends none at login (Google without `access_type=offline`, an IdP without `offline_access` in the scopes or without the refresh token grant), the user is never rechecked. Disabling such a user at the IdP blocks new SSO logins only. The running sessions stay until they expire: a cookie session 7 days after its last use (each use extends it), a CLI session after `cli_session_ttl` idle or `cli_session_max` (default 30 days). To end access at once, lock the user ([jit.md](jit.md#locks)) or remove the member.

### The IdP must keep the refresh token alive

The check needs a refresh token that still works about an hour after the login. If the IdP expires it sooner, the next check gets `invalid_grant` and Werbot revokes the sessions of every SSO user about an hour after login. To avoid this:

- Request the scope `offline_access` (add it to the scopes of the IdP in Werbot, and allow it for the client at the IdP), or
- set the IdP session idle time to at least 1 hour.

Keycloak: the default SSO Session Idle is 30 minutes, shorter than the 50-minute check interval. Without `offline_access` the refresh token expires and sessions are revoked about an hour after login. Use the scopes `openid email profile offline_access` with the client and role setup of the [table above](#set-up-an-idp) (tested), or raise **SSO Session Idle** of the realm to 1 hour or more. An offline token outlives the SSO session, but not a **Sign out** of the user by a Keycloak admin: it makes the user's earlier tokens stale, offline ones included, so the next check revokes the user's Werbot sessions.

Some IdPs issue a refresh token that can be used once. The job and a CLI renewal never ask with the same link at the same time, so they do not race for it.

## IdP unavailable

Discovery runs on every login and callback; Werbot does not cache it. When the IdP is down:

- A new SSO login fails and the browser returns to the login page with `Sign-in with the identity provider failed.`
- Running sessions are not revoked: the hourly check treats an unreachable IdP as no answer.
- Password login of members who have a password still works, in an organization that [requires SSO](#requiring-sso) only for owners.

See [failure-modes.md](failure-modes.md).

## When the account is busy

A sign-in locks the account of the person and then their membership, for a moment. That holds for a password, the second factor, an identity provider, a switch of the organization, and for the CLI and MCP clients. When something else has them, for example a large change of groups, the sign-in waits up to 2 seconds, and with the account up to 0.5 seconds for the organization, and lets go of everything. It tries three times, up to 8 seconds in all. After that nothing has changed:

- the web UI says that the server is busy. The attempt at the second factor is not counted, and the same code can be sent again. After a redirect to an identity provider the page is `/login?error=busy` and the sign-in starts there again;
- `werbot login` goes on by itself, and so does a device login: the token endpoint answers `temporarily_unavailable` for an authorization code and `slow_down` for a device code, and both stay valid. An MCP client gets `temporarily_unavailable` too;
- an approval on the authorization page stays open: approve again.

## Login from the CLI

`werbot login` opens the authorization page of the web UI in the browser ([cli.md](cli.md)). Without a web session the page sends the user to the login page, where the IdP button works as usual, and returns to the authorization page afterwards. The CLI session is then checked at every renewal as described above.

## External connectors (Enterprise)

Werbot Enterprise adds SAML and LDAP/Active Directory identity providers as module connectors (`sdk.AuthConnector`, [enterprise.md](enterprise.md)). They share the sign-in path of OIDC: [linking](#provisioning-and-linking), the [claims mapping](#claims-mapping), the cookie session and `auth.login` (`internal/identity/external.go`). An unlicensed connector shows no button, and a connector whose provider list fails is skipped; the other providers stay (`orgIdPs` in `internal/identity/sso_enforced.go`).

`ListIdentityProviders` gives each provider a `kind` (`oidc`, `saml`, `ldap`) and `password` (`proto/werbot/v1/auth.proto`); `StartLogin` has the same as `idp_kind` and `password`. The login page picks the way in by these fields (`web/src/lib/sso/login.ts`):

- **Redirect** (`password` false, SAML): a full page load of `GET /api/sso/<kind>/<idp_id>/start?next=<path>`; the IdP answers at `GET` or `POST /api/sso/<kind>/callback` (`internal/identity/sso/handler.go:55-57`). OIDC keeps its own `/api/oidc/` routes. The path to return to waits in the cookie `werbot_sso_next` (path `/api/sso/`, 10 minutes). The callback body is limited to 512 KiB. Werbot asks no second factor after a redirect login, as for OIDC.
- **Form** (`password` true, LDAP): the page asks for the login and the password of the directory and calls `AuthService.LoginExternal` (`internal/identity/rpc_external.go:16`). A user with a Werbot factor gets an `mfa_token` and passes the same second step as a password login; `CompleteMFA` opens the session and writes `auth.login` with `mfa` (`internal/identity/mfalogin.go`; the token is issued in `internal/identity/external.go`).

Answers:

The form messages are the ones the Connect client receives, with the core suffix of the error code (`: not found`, `: unavailable`, `: unauthenticated`, `: permission denied`).

| Case | Redirect (`start`) | Form (`LoginExternal`) |
| --- | --- | --- |
| Unknown kind or provider, or no redirect login | `404` | `NotFound` `identity provider not found: not found` |
| Feature not licensed | `403` `feature not licensed` | `NotFound` `identity provider not found: not found`: an unlicensed connector is passed over (`internal/identity/sso.go`) |
| Wrong login or password, user refused by the directory | - | `Unauthenticated` `invalid credentials: unauthenticated` |
| IdP or directory unreachable | redirect to `/login?error=sso` | `Unavailable` `identity provider unavailable: unavailable` |
| No account to link or create | redirect to `/login?error=sso` | `PermissionDenied` `no linked account: permission denied` |
| Too many attempts | redirect to `/login?error=sso` | `ResourceExhausted` `too many requests` |
| [Account busy](#when-the-account-is-busy) | redirect to `/login?error=busy` | `Unavailable` `busy, try again later: unavailable` |

The login page shows `/login?error=sso` as the toast `Sign-in with the identity provider failed.`, the same as for OIDC. `start`, the callback and `LoginExternal` count in `login:ip:<ip>` (100 per minute); `LoginExternal` also counts in `login:ipemail:<ip>:<login>` (10 per minute, login lower-cased; `internal/identity/sso.go`). A person signs in up to 30 times a minute through the providers of one organization, OIDC ones too (`external:<org_id>:<user_id>`, `internal/identity/signin.go`). Werbot never logs the password or the IdP answer, only the reason of a failure.

### Recheck of connector links

The `idp.recheck` job (every 10 minutes, links not checked for 50 minutes) asks each connector about its stale links, beside the OIDC links and [as many in a run](#how-many-people-one-run-checks) (`internal/identity/oidclogin/recheck.go:208`, `internal/identity/recheck_connectors.go:37`):

- The user is inactive (deleted or disabled in the directory): Werbot disables the membership with the source `recheck:<kind>:<idp_id>` ([Disabling a member](#disabling-a-member), `internal/identity/recheck_connectors.go:110`). The last enabled owner stays enabled and only loses the cookie and CLI sessions (`idp.recheck.revoke`) and the support access to other organizations; a connection to a gateway from before that opens no new session. A user who is active again is not reactivated.
- The user is active: the mapping is synced from the user's current groups (`idp.recheck.sync` when anything changed).
- The IdP or directory is unreachable, or the check fails or times out (10 seconds per link): nothing changes, and the link is asked again 50 minutes later.
- The answer cannot be applied because other work holds the locks of the user: Werbot tries up to 3 times. After that nothing has changed, and the next run asks about the link again (`sdk.LinkReleaser`). So does a link that a run had no time for.

A CLI renewal ([cli.md](cli.md)) rechecks only OIDC links. Connector links are rechecked only by `idp.recheck`, so a user disabled in the directory keeps access for up to about 1 hour. To cut access at once, lock the user ([jit.md](jit.md#locks)).

When a SAML IdP or a directory is down, new logins through it fail, running sessions stay and password login still works ([failure-modes.md](failure-modes.md)).

## Disabling a member

A membership can be disabled without removing the member (`membership.disabled_at` and `disabled_reason`). Three sources do it:

- SCIM, when the IdP sets `active` to false or deletes the user (Enterprise, reason `scim`).
- An SSF event `account-disabled` or `account-purged` (Enterprise, reason `ssf`).
- The `idp.recheck` job, when a connector reports the user inactive (reason `idp`, [Recheck of connector links](#recheck-of-connector-links)).

A removal passes through the same state for a moment (reason `removed`, [Removing a member](#removing-a-member)).

`identity.Deprovision` (`internal/identity/deprovision.go:138`) runs in one transaction of the caller, and a failed step rolls back all of it. SCIM closes the access first, in a short transaction of its own (`identity.CloseAccess`: the membership, `sessions_revoked_at` and the event), so the person is out even while the rest waits for others. For a member who is disabled already it ends what is left, and where nothing is left it writes nothing. The steps:

- It sets `disabled_at` and the reason.
- It deletes the member's cookie sessions and revokes the CLI sessions, agent profiles and MCP clients included, with the reason `deprovision`. Approved CLI logins that have not fetched their tokens yet and logins waiting for the second factor end too.
- It revokes the member's grants and cancels the member's pending requests (`internal/access/deprovision.go:16`).
- It ends the agent runs the member sponsors with `sponsor_disabled` (`internal/agentic/deprovision.go:16`).
- It asks the gateways to terminate the member's open sessions (`internal/session/deprovision.go:20`). The request goes out at commit.
- It records the time of the revoke in `membership.sessions_revoked_at`. A session whose user the server authenticated at or before that time no longer starts (`sessions revoked`): one in flight at the commit (authenticated, not yet recorded) and a new channel of a connection opened before the revoke are refused. A new login or connection starts sessions as before. Both times come from the database clock. Gateways older than this release send no authentication time, so until a pool is upgraded its sessions keep the earlier behavior: only the sessions recorded at the revoke end.
- It writes `member.deprovision` by the system, with `reason` and `source`.

Open SSH sessions end within 2 seconds of the commit, with `terminated`, or with `access_revoked` when the next policy snapshot comes first. The target from the IdP request to the cut is 5 seconds. The policy snapshot forbids the member as a whole (`member:disabled`, `internal/policy/compile.go:76`), so team bindings and new channels in an open connection are refused too. A disabled member cannot sign in: the login answers `membership disabled`, and SSH keys, CLI certificates, refresh tokens and cookies stop working. The Members page shows the member as **Disabled**, with the source in the tooltip.

**Last owner.** The last enabled owner is never disabled. SCIM answers `400` `last owner cannot be disabled`, an SSF event is recorded as `rejected`, and `idp.recheck` only ends that owner's sessions. Keep a second owner who signs in with a password, outside the IdP.

**Reactivation.** Three ways enable the member again and write `member.reactivate`:

- SCIM `active` true, a `POST /Users` with `active` true included. A `POST /Users` without `active` keeps the state of an existing membership.
- An SSF event `account-enabled`.
- **Reactivate** on the Members page (`MemberService.ReactivateMember`, `internal/identity/reactivate.go:46`): an owner or admin with a fresh second factor; only an owner reactivates an owner.

Before the membership is enabled, everything that is left of the earlier access ends. An access request of the member that is still being created is waited for; when it takes too long, the answer is `busy, try again later` (SCIM: `503`), and the member stays disabled. A member who is being removed is not enabled: finish the removal first.

The role and the teams stay as they were. Nothing that ended comes back: the member signs in again, and grants, requests and agent runs are made again. `idp.recheck` never reactivates.

A reactivation on the Members page does not reach the IdP: SCIM still holds the user as inactive, and the IdP sends nothing new until the user changes there. Enable the user at the IdP too.

## Removing a member

**Remove** on the Members page (`MemberService.RemoveMember`) has two steps:

1. A short transaction disables the membership with the reason `removed` and writes `member.deprovision`. From then on every way in is closed. The next policy snapshot also ends the open sessions.
2. The gateways are asked to end the open sessions, with a `session.terminate` event for each. The membership is deleted, with the sign-ins, agents, grants and requests that belong to it, and `member.remove` is written.

The open sessions usually end within 2 seconds, later when the server is overloaded.

Each step tries three times when others hold the rows. When the first one gives up, nothing has changed, and the answer is `the member has not been removed, try again later`. When the second one gives up, the answer is `the access of the member is closed, but the removal is not finished, try again`. The Members page then shows the member as **Removal not finished**, and **Remove** finishes it. Until then nothing lets the member in or enables the membership: not **Reactivate**, an invitation, SCIM, Shared Signals or a sign-in at an identity provider. Afterwards the person can be invited or provisioned again.

## Audit

| Event | When |
| --- | --- |
| `auth.login` | Sign-in; data has `method` (`oidc`, `saml`, `ldap`; `switch` for a [switch](organizations.md) into the organization), `idp_id`, `role` when the role changed and `mfa` after a second factor. |
| `idp.recheck.revoke` | The IdP refused a user's refresh token, or a connector reported the last enabled owner inactive, and the sessions were revoked. |
| `member.deprovision` | SCIM, SSF or `idp.recheck` disabled a member; data has `reason` and `source`. The actor is the system. With the reason `removed` it is the first step of a removal, and the actor is who removes the member. |
| `member.remove` | A member was removed. |
| `member.reactivate` | A disabled member was enabled again; data has `source` (`ui` for the Members page). |
| `member.sessions.revoke` | An SSF event ended a member's sessions without disabling the member; data has `reason`, `sessions` (how many it asked to end; one that somebody had asked to end before does not count) and `gateway_away` (how many of these are on a gateway without a link: they end when it is back, see [failure-modes.md](failure-modes.md#a-gateway-without-a-link-to-the-server)). |
| `idp.recheck.sync` | A connector recheck changed the teams or the role of a user. |
