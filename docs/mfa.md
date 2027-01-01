# Multi-factor authentication

Werbot asks a second factor in four places:

- **Web login** of a user who has a factor.
- **SSH and `werbot connect`**, when an [MFA rule](#mfa-rules) covers the resource.
- **Web terminal**, under the same rules.
- **Admin actions** (fresh MFA) in the web UI and the CLI.

Agents never meet a second factor: an agent token, an agent run and an agent profile cannot enroll, confirm or step up, and an MFA rule never applies to them ([agents.md](agents.md)). A command that needs MFA is refused for an agent with the normal denial text.

## Factors

Users manage their factors on **Profile, Two-factor sign-in** (`/profile/mfa`).

| Factor | Use |
| --- | --- |
| TOTP | A six-digit code from an authenticator app (30-second steps, one step of clock skew allowed). A code works once: the same code is refused a second time. |
| Passkey (WebAuthn) | A passkey or a security key in the browser. Several may be enrolled. |
| Recovery codes | Ten one-time codes, shown once when generated. They work for the web login only. They do not step up admin actions and never meet an SSH rule. A login finished with a recovery code counts as a fresh factor for 5 minutes, so the user can replace a lost factor right after it ([Lost factors](#lost-factors)). |

Adding, removing or regenerating factors needs a [fresh second factor](#fresh-mfa-for-admin-actions) once the user has one. The first enrollment does not. Confirming a new TOTP or passkey in the browser counts as a fresh factor for 5 minutes; in the CLI it does not.

A password login of a user with a factor answers with a `mfa_token` instead of a session. The token lives 5 minutes and finishes with a passkey, a TOTP code or a recovery code. The IdP login of [SSO](sso.md) asks no Werbot factor.

### WebAuthn needs a domain name

Passkeys need HTTPS or `localhost`, and a domain name in `WERBOT_WEB_URL`. When the host of `WERBOT_WEB_URL` is an IP address, passkeys are off: the server logs a warning, `Methods` never list `webauthn`, and passkey calls answer `passkeys need a domain name in WERBOT_WEB_URL`. TOTP works.

A user who has only passkeys, no TOTP and no recovery codes, cannot sign in on such a server: the login fails closed. Enroll TOTP or generate recovery codes first, or serve the UI on a domain name.

Browsers: current Chrome, Edge, Firefox and Safari (the UI parses WebAuthn JSON with the browser's own functions). Playwright tests cover Chromium only.

## Requiring MFA

The organization setting `require_mfa` (**People, Single sign-on**, owners and admins) takes:

| Value | Who must have a factor |
| --- | --- |
| `off` | Nobody (default). |
| `admins` | Owners and admins. |
| `all` | Every member. |

A user who must have a factor and has none can reach only the sign-in, MFA, system and profile calls until they enroll one, and can end their own support access: other API calls answer `mfa enrollment required` (403), and the web UI leads to `/profile/mfa`. The enrollment itself counts as a fresh factor, so admin actions in the next 5 minutes ask no step-up.

## MFA rules

An MFA rule asks a second factor before a person connects to a resource. Owners and admins manage rules on **Policies, MFA rules** (`/policies/mfa`, `PolicyService`).

| Field | Meaning |
| --- | --- |
| Subjects | Users, teams or everyone. Not agents. |
| Resources | A selector, as for other policies. |
| `max_age` | How young the factor must be: 30 seconds to 24 hours, whole seconds. |
| `strength` | `any` (TOTP or passkey) or `webauthn` (passkey only). |

When several rules cover a connection, all must be met.

A factor is recorded for the key or the certificate the user connected with (`key:` or `cert:` and the fingerprint). Another connection with the same key within `max_age` needs no new factor (the reuse window). A passkey confirmation counts as `webauthn`, a TOTP code as `any`. A TOTP code never meets a `webauthn` rule.

## SSH

When a rule asks for a factor, the gateway answers the key with a second step. The client sees this prompt, with `<url>` the confirmation page and `<code>` a code that the page shows too:

```
Open <url> (code <code>): 
```

For a rule of strength `any` the prompt also offers TOTP:

```
Open <url> (code <code>) or enter TOTP: 
```

The user either:

1. opens the page, checks that the code matches, confirms with a passkey, and presses Enter (an empty answer), or
2. types a six-digit TOTP code.

Another answer asks again. The wait ends after 60 seconds with `Permission denied (MFA timeout)`. After too many wrong codes the user reads `Too many MFA attempts, try again later`.

- The gateway reads the challenge status every 2 seconds, and a confirmation also wakes it at once through the server stream ([failure-modes.md](failure-modes.md)).
- The page `<WERBOT_WEB_URL>/mfa/<id>` shows the resource, the gateway, the client IP and the code; only the user of the challenge can confirm it. Another user's challenge answers `not found`.
- With a menu login (`ssh user@gateway`) and with a shell the question is asked on the terminal. An exec command without a terminal prints the notice and waits for the browser confirmation only; it cannot read a TOTP code.
- A factor passed at login (the second step before the session opens) counts for every channel of the same connection until it closes (a second shell, an exec or SFTP over one connection).
- A factor asked on a channel (a menu login, or a rule that applied only after the login) is not kept for the connection. It is recorded for the key, so another channel passes while the rule's `max_age` holds and asks again after it.
- A port forward (`ssh -L`) cannot ask: without a factor passed at login it is refused with `MFA required, reconnect to confirm`.
- Agents are never asked ([agents.md](agents.md)).

### OpenSSH, `werbot ssh`, `werbot connect`

- **Plain OpenSSH** (also `ssh-config`): the prompt shows in the terminal. Open the URL yourself.
- **`werbot ssh`** starts `ssh` with `SSH_ASKPASS` set to the `werbot` binary and `SSH_ASKPASS_REQUIRE=force`. The helper opens the browser, prints `Opened <url> (code <code>), waiting for confirmation`, and reads the TOTP code from the terminal when you type one. Any other question is shown and read as is; the helper never answers by itself. `SSH_ASKPASS_REQUIRE` needs OpenSSH 8.4 or later.
- **`werbot connect`** answers the same prompt itself, in-process.
- **`werbot agent run`** removes `SSH_ASKPASS` and `SSH_ASKPASS_REQUIRE` from the environment of the agent.

| Client | MFA through the prompt |
| --- | --- |
| OpenSSH 8.4 or later (Linux, macOS) | `werbot ssh` works with the browser or a typed code. |
| OpenSSH before 8.4 | Ignores `SSH_ASKPASS_REQUIRE`: the prompt appears on the terminal and the user opens the URL by hand. |
| Windows OpenSSH | Support for the helper varies. Use the prompt on the terminal, or `werbot connect`. |
| Other clients | Must support keyboard-interactive and show the prompt. |

The certificate of a CLI session lives 1 hour and renews 10 minutes before its end. A factor is recorded for the certificate (`cert:`), so the reuse window of `werbot ssh` ends with the certificate: at most about 50 minutes, whatever `max_age` says. After a renewal the next connection asks again.

## Web terminal

The web terminal asks no prompt. When an MFA rule covers the resource and the session of the browser has no factor of the rule's age and strength, the WebSocket closes with `4001` (`mfa_required`) ([web-terminal.md](web-terminal.md#close-codes)). The UI then opens a step-up dialog (a passkey first, when the user has one), and the user opens the terminal again. A TOTP step-up does not meet a rule of strength `webauthn`.

A web terminal opened with a Bearer token (not a browser cookie) has no browser session to bind a factor to: under an MFA rule it always gets `4001`.

## Cloud consoles

A `gcp_console` or `azure_portal` resource has no gateway that could ask later, so an MFA rule must hold when the person opens the console. Only a factor of the same browser session counts, as for the web terminal. Without one of the rule's age and strength the step-up dialog opens. A login with a recovery code does not meet the rule, and a TOTP step-up does not meet a rule of strength `webauthn` ([idp-consoles.md](idp-consoles.md#what-opening-a-console-checks)).

## Fresh MFA for admin actions

Admin actions need a second factor passed within the last 5 minutes. Without it the call is refused with `mfa required` and the UI shows a step-up dialog (`StepUpDialog`) before it repeats the call. The check applies when the user has a factor, or when `require_mfa` asks one of the user's role.

The guarded actions:

- access requests: approve, deny, revoke a grant, review a break-glass access; a break-glass request itself;
- approval policies, locks, bindings: create, update, delete;
- command, class, folder, terminal, custom Cedar and MFA rules, resource rules: create, update, delete;
- gateways and join tokens: create, delete; apps domain of a pool: set, delete;
- members: invite, change role, remove; team members: add, remove;
- resource credentials: set, clear, clear the host key;
- organization settings;
- the own recording bucket: set, remove ([organization-data.md](organization-data.md#own-recording-bucket));
- an export of the organization: start, download ([organization-data.md](organization-data.md#start-and-download)). The page asks for the factor before it starts the download; the link itself answers 403 without a fresh one;
- identity providers: create, update, delete ([sso.md](sso.md));
- verified domains: add, verify, delete ([sso.md](sso.md#verified-domains));
- the own organization: delete, restore;
- [support access](support-access.md): ask for it, approve, deny, revoke, and switch into the organization that gave it; ending your own access needs no factor;
- children of an [MSP](msp.md) (Enterprise): create, invite the first owner, set or remove a quota, enter, generate the signing key of the usage report;
- the installation: create, suspend, block, resume and delete an organization, change the installation settings, delete an account, take the right of an instance admin away ([organizations.md](organizations.md)); the Enterprise license: upload, delete;
- OIDC clients of applications: create, change, rotate the secret, delete ([idp.md](idp.md));
- cloud consoles (`gcp_console`, `azure_portal`): create, change the settings; a new name or new labels ask for nothing ([idp-consoles.md](idp-consoles.md#before-you-start));
- the signing key for cloud consoles: make the next key, put it to use ([idp-consoles.md](idp-consoles.md#change-the-signing-key)).

Changing your own factors also needs a fresh factor once you have one.

Step-up in the web UI uses a passkey or a TOTP code. A recovery code does not step up. In the CLI, `werbot request --break-glass`, `werbot approve` and `werbot deny` step up on demand: the CLI prints the prompt

```
Open <url> (code <code>) or enter TOTP: 
```

and the user confirms with a passkey in the browser and presses Enter, or types a TOTP code. A user with only TOTP gets `Enter TOTP: `. The CLI opens the page only when it is on the host of the server of the profile. With a separate web UI ([web.md](web.md)) and a profile on the API host, a user with TOTP gets `Enter TOTP: ` and the page is not opened; a user with only passkeys cannot step up from that profile (log in with `--server` set to the web UI address). The step-up is recorded for the CLI session and counts for 5 minutes. An agent token cannot step up.

## Lost factors

- A user who lost a passkey or the TOTP app signs in with a recovery code. That login counts as a fresh factor for 5 minutes: remove the lost factor and enroll a new one on **Profile, Two-factor sign-in** within that time. Then generate new recovery codes.
- A lost passkey that someone else may hold can be refused at once with a [lock](#locking-a-passkey) by an owner or admin.
- A user who lost every factor and every recovery code cannot sign in with a password. Werbot has no admin reset of factors, in the UI or the API. An operator with database access can delete the user's rows from `totp_secret`, `webauthn_credential` and `mfa_recovery_code`; this is not audited. Removing the member and inviting again does not help: factors belong to the user, not to the membership.

## Locking a passkey

A lock with the target `mfa_device` and the id of a passkey refuses that passkey for every MFA step (login, step-up and challenge confirmation) until the lock ends. Create it on **Locks** ([jit.md](jit.md#locks)); the target must be a passkey of a member of the organization.

## Rate limits

Counters live in PostgreSQL, so every replica shares them. A refused call answers `ResourceExhausted` (the UI shows `Too many requests, try again later`). When the database is unreachable, the limit check fails and the login is refused, never allowed.

| Limit | Key | Window |
| --- | --- | --- |
| Login: 100 attempts | client IP | 1 minute |
| Login: 10 attempts | client IP and email | 1 minute |
| Password reset: 3 requests | email | 1 hour |
| Password reset: 100 requests, together with login attempts | client IP | 1 minute |
| Change of the own email: 5 requests | user | any 60 minutes |
| Invitations: 500, or 10 on the plan Free | organization | any 60 minutes |
| Letters to one mailbox: 3, and 6 a day | mailbox | any 60 minutes, any 24 hours |
| TOTP and recovery code: 5 attempts, **successful ones too** | user | 5 minutes |
| Switch to another organization: 30 | user | 1 minute |
| Approved CLI, device and MCP sign-ins and new agent profiles: 300 together | user | 1 minute |
| New access requests, command approvals and plans, by hand and by agents: 300 together | organization and user | 1 minute |
| Break-glass requests: 30 by hand, and 30 by all agents of the user together | organization and user | 1 minute |
| Access requests during a support access: 30 | organization and user | 1 minute |
| `POST /oauth/token`: 60 requests | client IP | 1 minute; answers 429 with `Retry-After: 60` |
| Device flow poll faster than 5 seconds | device code | the token endpoint answers `slow_down` |

Notes:

- The MFA counter counts successes. A user who is busy (many connects, each with a TOTP code) can lock their own MFA for up to 5 minutes. A passkey confirmation does not count.
- Without a trusted proxy the server cannot see client IPs: all users share one IP bucket. Set `WERBOT_TRUSTED_PROXIES` ([configuration.md](configuration.md#behind-a-reverse-proxy)).
- Letters to a mailbox have two counts. Invitations of organizations on a paid plan or without a plan have one. Changes of an email, invitations on the plan Free and the sign-up of a module share the other. An address with and without `+tag` is one mailbox. Only the invitations of your own installation count for the exact address, so `team+anna@` and `team+ben@` do not share a limit. Password resets are in neither, so nobody can use up the resets of somebody else with other letters. The letter that confirms the deletion of an account goes out 3 times an hour for the account; while the person has not proved the address, it also counts with the letters of strangers.
- A refused invitation or change of an email uses up no letter of the mailbox. When the mailbox has had enough letters, the attempt still counts for the organization or the user. The answer names the time from which the next one is possible.
- Counter keys contain email addresses and client IPs; those of letters contain the SHA-256 of the mailbox. A job deletes keys older than 2 hours, and those with a limit for any 60 minutes or 24 hours after a day.
- The requests of an agent count for its sponsor. Only the break-glass requests of agents have a count beside the one of the sponsor, so they never use up the emergency access of that person. A command that finds its open or approved request, or a step of an approved plan, does not count. A plan counts before its steps are checked, also when none of them needs an approval or the plan is refused. An access or break-glass request that is refused for another reason, such as no policy for it or an unknown resource, counts. Past the limit nothing is stored, audited or mailed, and the command does not run ([policies.md](policies.md#command-approvals)). Of the break-glass requests refused in a minute, only the first by hand and the first by an agent of the person are audited, as `access.request.limit`.
- Agents use the token endpoint too (token exchange): a shared NAT can reach 60 requests per minute.

## Audit

| Event | When |
| --- | --- |
| `auth.login` | A sign-in; data has the method (`password`, `oidc`, `saml`, `ldap`, or `switch` for a switch into the organization). |
| `auth.mfa.fail` | A wrong code or assertion. |
| `lock.create`, `lock.delete` | A `mfa_device` lock. |
