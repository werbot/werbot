# Sign in to applications with Werbot

An application behind Werbot can let people sign in with their Werbot account. They do not need a second password, and the application learns who they are and which teams or role they have. Werbot is then the identity provider (IdP) of the application, and the two talk OpenID Connect (OIDC).

This page is for web applications that you publish as a `site` resource ([apps.md](apps.md)). To let people open the Google Cloud console or the Azure portal with their Werbot account, read [idp-consoles.md](idp-consoles.md). To let people sign in to Werbot itself with Google, Okta or Keycloak, read [sso.md](sso.md).

## Terms

| Term | Meaning |
| --- | --- |
| Issuer | The address of Werbot, exactly as in `WERBOT_PUBLIC_URL`. The application uses it to find Werbot and to check who signed a token. A new `WERBOT_PUBLIC_URL` is a new issuer: set up every application again. One that stores the issuer with its accounts treats everybody as a new person. |
| Discovery URL | `<issuer>/.well-known/openid-configuration`. A document with all the other addresses. Many applications read it themselves. |
| Client | The entry in Werbot for one application. It has a client ID (starts with `wapp_`) and a client secret (starts with `wsec_`). |
| Redirect URI | The page of the application that Werbot sends people back to after they sign in. Applications also call it callback URL. |
| ID token | A signed note from Werbot to the application: this is the person, these are their groups. |
| Claim | One value in the ID token, for example `email`. |
| PKCE | An extra check that a stolen sign-in code cannot be used by somebody else. |

## Before you start

- You are an owner or an admin. If you have a second factor, Werbot asks for it before a change ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).
- `WERBOT_PUBLIC_URL` is an `https://` address. The server of the application must reach it and trust its certificate, because it fetches the tokens there. The browsers of your users must reach `WERBOT_PUBLIC_URL` and `WERBOT_WEB_URL`.
- The clock of the application's server is right. The tokens are valid for five minutes, so a wrong clock breaks the sign-in.
- The application keeps one local administrator account. You need it when the sign-in settings are wrong.

## Set up an application

1. **Apps domain.** Give the gateway pool an apps domain, for example `apps.example.com`, with its certificate ([apps.md](apps.md#apps-domain)). Without it there is no client: Werbot answers `apps domain is not configured`.
2. **Resource.** Create a resource of type **Web application** (`site`) in that pool. It needs the address of the application as the gateway reaches it (`upstream`) and a name that can be its subdomain; the fields are explained in [apps.md](apps.md#add-an-application). Pick the preset of your application if there is one: `argocd`, `grafana-oauth`, `harbor`, `portainer-oidc` or `rancher-oidc` ([apps-presets.md](apps-presets.md#choose-a-preset)). Any other application that speaks OIDC works without a preset.
3. **Access.** Give yourself and the people or their teams a binding to the resource on its **Access** tab. Only people with a binding or a grant can sign in, and an owner or admin has no access without one either.
4. **Open it once.** Open the application from the dashboard and check that it loads. Fix this first: the sign-in comes back through the same address.
5. **Client.** Open the resource, tab **Settings**, card **Sign in with Werbot**, and press **Create OIDC client**. A dialog shows the client secret. Copy it now, because Werbot never shows it again.
6. **Redirect address.** Look at **Redirect URIs** on the card. With a preset the right address is already there. Without one Werbot fills in only the start page of the application: replace it with the callback address from the application's documentation and press **Save**.
7. **Application.** Enter the values below in the OIDC (or OAuth) settings of the application. Some applications have a form for them, others a configuration file. The page about OIDC in the application's own documentation names the place; for the five presets the words to search for are [below](#applications).
8. **Test.** Open the application in a private browser window, sign in to Werbot, then use the application's button for the new sign-in.

| The application asks for | Enter |
| --- | --- |
| Issuer, provider URL, OIDC endpoint | **Issuer** from the card |
| Discovery URL, well-known URL | **Discovery URL** from the card |
| Client ID | **Client ID** from the card |
| Client secret | The secret from the dialog |
| Scopes | `openid email profile groups` |
| The claim for the account: user identifier, user name | `sub`, not `email` or `name` ([why](#which-account-a-person-gets)) |
| Redirect URL, callback URL | The same address as in **Redirect URIs** |
| PKCE | On, method `S256` |
| Authorization URL | `<issuer>/oauth/authorize` |
| Token URL | `<issuer>/oauth/token` |
| Userinfo URL, sometimes API or resource URL | `<issuer>/oauth/userinfo` |
| Keys, JWKS URL | `<issuer>/oauth/keys` |
| Signature algorithm | `ES256` |
| How the client sends its secret | `client_secret_basic` or `client_secret_post` |

The last six rows matter only when the application does not read the discovery document. The API has the same functions: `GetOIDCClient`, `SetOIDCClient`, `RotateOIDCSecret` and `DeleteOIDCClient` of `AppService`.

### Redirect addresses

Werbot sends a sign-in only to an address from the list, compared character by character. `https://wiki.apps.example.com/callback` and `https://wiki.apps.example.com/callback/` are two different addresses.

- An address starts with the address of the application, `https://<slug>.<apps domain>/`. Another host is refused.
- It has no `?`, no `#` and no user name. It is not under `/.werbot`, which belongs to the gateway.
- One client has 1 to 10 addresses.

The list does not follow a change of the application's address. The sign-in then stops until you enter the new addresses on the card and in the application. The address changes when you change one of these:

- the subdomain of the resource
- the name of the resource, when its subdomain is empty
- the gateway pool of the resource
- the apps domain of the pool

Werbot does this on purpose: the old address may belong to another application by then.

A new preset does not change the list either. If the new preset has another redirect path, enter it on the card.

### PKCE

**Require PKCE (S256)** is on for a new client. Leave it on. Then a code that leaks on its way is useless without a value that only the application knows.

Switch it off only when the application cannot do PKCE. You notice that by the error `invalid_request` with the text `PKCE S256 required`. Without PKCE a sign-in still needs the client secret and an exact redirect address. The resource then shows the badge **PKCE off**, and the change is in the audit log.

## Change the client secret

The old secret stops working at the moment you rotate it. There is no time when both work. Until the application has the new one, nobody can start a new sign-in there. People who are already signed in to the application keep working.

1. Choose a quiet moment. Sign in to the application as an administrator, if needed with the local account, and open its OIDC settings.
2. Find out how the application takes the new value: by saving a form, or by a change of a file and a restart.
3. In Werbot press **Rotate secret** on the card and confirm. Copy the new secret from the dialog.
4. Enter it in the application at once and save, or restart it.
5. Test the sign-in in a private window.

If you lose the new secret before you have entered it, rotate again. Rotate at once when a secret has leaked.

**Delete client** ends the sign-in through Werbot for this application. A new client gets another client ID, so you have to enter both values again.

## What the application receives

The ID token and the userinfo answer say the same about the person, whatever scopes the application asked for:

| Claim | Value |
| --- | --- |
| `sub` | The Werbot user id. It never changes. Use it as the key of the account. |
| `email`, `name` | What the person wrote in their Werbot profile. Werbot does not check a new email. Never use them to decide who somebody is or what they may do ([why](#which-account-a-person-gets)). |
| `groups` | A list of team names, or the role ([below](#groups-and-roles)). |
| `org_id` | The id of the organization that owns the resource. |

The ID token also has `iss` (the issuer), `aud` (the client ID), `iat`, `exp` (five minutes later) and `nonce` when the application sent one.

| Scope | Effect |
| --- | --- |
| `openid` | Required. Without it the application gets `invalid_scope`, and `invalid_request` when it sends no scope at all. |
| `email`, `profile`, `groups` | Accepted. They do not change the claims: all of them are always sent. |
| `offline_access` | Dropped without an error. There is no refresh token. |
| Any other | Ignored. |

Werbot does not send `email_verified`, `preferred_username` or `auth_time`. An application that insists on one of them is not supported. Do not go by the lists in the discovery document here: it names these three claims and the scope `offline_access`, which Werbot does not provide, and it leaves out the scope `groups`, which works.

### Which account a person gets

The application must recognize people by `sub`. People change their name and email themselves in their Werbot profile. Werbot does not check that a new email belongs to them, it only refuses one that another Werbot user has. The application cannot see this, because Werbot sends no `email_verified`.

If the application finds accounts by email, a member can take an address that no Werbot user has and reach the account with that address in the application. This can be its local administrator. Rights that the application gives to an email or a name are open in the same way.

- Set the key of the account to `sub`.
- Turn off any setting that finds or links existing accounts by email.
- Give rights by `groups`, not by email or name.
- Do not connect an application that can recognize people only by email or name.

What to look for in the five applications is [below](#applications).

### Groups and roles

What `groups` holds depends on the preset and on the role rules of the resource (tab **Settings**, **Role rules**, [apps-presets.md](apps-presets.md#roles)):

| Resource | `groups` |
| --- | --- |
| No preset, or a preset without OIDC sign-in | The names of the person's teams in the organization. |
| One of the five OIDC presets, no role rules | The same team names. |
| An OIDC preset with role rules, one names a team of the person | A list with one entry: the role of the first rule that matches. No team names. |
| An OIDC preset with role rules, none matches | An empty list. |

Werbot sends the name of a role as you typed it. What that name may do is set in the application.

- Without role rules a team named like a role of the application, for example `Admin`, can give that role there. Use role rules, or keep such names out of your teams.
- A change of teams or role rules reaches the application at the person's next sign-in there. The gateway does not end the session for it.

## What a sign-in checks

Werbot shows no consent page. When the person is signed in to Werbot and may open the application, the sign-in finishes by itself. When they are not signed in to Werbot, they sign in first and then continue. Somebody who has to set up a second factor at that point starts again from the application afterwards. The whole sign-in has to finish within 10 minutes.

| Rule | Does it apply? |
| --- | --- |
| Membership, disabled members | Yes, at each step: at the start, when the application fetches the tokens and when it reads userinfo. |
| Bindings, grants, locks, network, country and schedule rules, custom policies | Yes, when the sign-in is approved. |
| Access requests | A person without a binding or a grant is refused. The sign-in does not create a request: ask for access in Werbot first ([jit.md](jit.md#access-requests)). |
| [MFA rules](mfa.md#mfa-rules) | Only when the gateway opens the person's session at the application, as for any visit ([apps.md](apps.md#sign-in)). When the factor of the Werbot session is older than the rule allows, or too weak, the gateway answers `403`. A gateway session that is already open is not asked again until it ends (1 hour without requests, or the maximum duration of the resource). A new sign-in to the application passes through it, even when the factor has become too old. |
| Command rules, approvals, masking, query log, session limits | Yes, by the gateway, for every request to the application as before. |
| AI agents, CLI tokens | They cannot sign in to an application this way. It takes a browser session. |

A person without access normally does not get as far as the application, because the gateway stops them first. If they do, the application receives the error `access_denied`. A disabled member gets no code and no token.

The tokens are for the application only. The API of Werbot and its MCP endpoint refuse them.

## What a sign-in does not do

- **It does not end the application's own session.** After the sign-in the application keeps its own session, often for days. Werbot cannot end that session. When you take access away, the gateway refuses that person's requests to the application's Werbot address, so they cannot use the old session there. It still works for anybody who can reach the application past the gateway. So let the application accept connections from the gateways only, and set a short session time in the application.
- **It does not remove the account.** The account in the application stays, with its API keys and personal tokens. Remove them there when somebody leaves.
- **The tokens live five minutes and are not renewed.** There is no refresh token. An application that uses the ID token as its session asks for a new sign-in every five minutes. Revoking a token at `/oauth/revoke` has no effect.
- **Userinfo works for up to five minutes after access has ended.** With a token it already has, the application can read the claims of a person who lost only the binding. For a disabled or removed member userinfo is refused at once.
- **There is no common logout.** Signing out of Werbot does not sign the person out of the application, and the other way round. On a shared computer sign out of the application too. Otherwise the next person who may open it continues there as you, and the query log of Werbot names them, not you.
- **It does not ask again.** `prompt=login` and `max_age` have no effect.

## What the application must do itself

Any web page can start a sign-in to your application, and it ends without a click when the person is signed in to Werbot and has access. Every web sign-in without a consent page works like this. The application protects its users with the parameter `state`:

- The application must create a new `state` for each sign-in, tie it to the browser that started it (usually with a cookie), and refuse an answer with another `state`. PKCE and `nonce` do not replace this. Without it a person can end up in somebody else's account, or their sign-in can complete one that another person began.
- Check this when you write the client yourself or use a plugin that you do not know.

Werbot gives the code only to the browser that approved the sign-in. For this the address `/oauth/authorize/callback` carries a value named `proof`:

- Do not copy or share an address with `proof` in it.
- A proxy or load balancer that logs full URLs records the `proof`, and the `code` on the way to the application. Turn off the logging of the query for `/oauth/authorize/callback` and for the redirect addresses of your applications.
- When the gateway session ends during a sign-in, the `code` also passes through `/apps/<id>/open` on the address of Werbot, and through `/.werbot/login` and `/.werbot/callback` on the address of the application. Turn off the logging of the query there too. The code alone opens nothing without the client secret.
- The logs and the query log of Werbot do not contain these values.

## Applications

The settings below come from the documentation of the applications. We have not tried these applications with Werbot, so test the sign-in on your version. "Not verified by us" marks what we could not confirm in the documentation either. The common values are in the [table above](#set-up-an-application). Where each application keeps these settings is in its own documentation: search there for the words in the second column.

| Preset | Search for | Redirect path | PKCE |
| --- | --- | --- | --- |
| `argocd` | "Argo CD OIDC", `enablePKCEAuthentication` | `/auth/callback` | Argo CD 3.1 or later |
| `grafana-oauth` | "Grafana Generic OAuth" | `/login/generic_oauth` | yes |
| `harbor` | "Harbor OIDC" | `/c/oidc/callback` | Harbor 2.13 or later |
| `portainer-oidc` | "Portainer OAuth", "Resource URL" | `/` | we found no sign of support; not verified by us |
| `rancher-oidc` | "Rancher OIDC", "Enable PKCE (S256)" | `/verify-auth` | yes |

### Argo CD

- Set `url` to the address of the application, `https://<slug>.<apps domain>`.
- From version 3.1 set `enablePKCEAuthentication`. For an older version leave it off and switch **Require PKCE** off on the card.
- Give the groups rights in the RBAC settings of Argo CD. A person whose group has no rule gets only `policy.default`, which means no access while that is empty.
- The setting `scopes` in the RBAC settings names the claims that can give rights. Keep `groups` there, without `email` and `name`. Not verified by us.
- Argo CD uses the ID token as its session. People may therefore have to sign in again every five minutes. Not verified by us: test this before you announce the new sign-in.

### Grafana

- Use Generic OAuth. Set `root_url` to the address of the application and `use_pkce` to `true`.
- Role rules have no effect until Grafana reads the role: set `role_attribute_path` to an expression over `groups`.
- A person without a matching group gets the role in `auto_assign_org_role`. With `role_attribute_strict = true` Grafana refuses the sign-in instead.
- Keep the search for accounts by email off (`oauth_allow_insecure_email_lookup`). Not verified by us.
- Do not use `email` or `name` in `role_attribute_path`.

If you want only the role and no sign-in button, the preset `grafana` with a signed header is simpler ([apps-presets.md](apps-presets.md#set-up-the-application)).

### Harbor

- Write the scopes with commas: `openid,email,profile,groups`. The groups claim is `groups`.
- Harbor uses PKCE by itself from version 2.13. For an older version switch **Require PKCE** off on the card.
- Set the claim for the user name ("Username Claim") to `sub`. Not verified by us.
- The group filter of Harbor does not keep anybody out. Use the binding in Werbot for that.
- The CLI secret that Harbor gives people for `docker` and `helm` stops working together with the ID token, after five minutes. Use robot accounts there.

### Portainer

- The preset is marked for Portainer Business. Whether the free edition is enough is not verified by us.
- **Resource URL** is the userinfo URL. Portainer reads the person from it.
- Set the claim that identifies the user ("User identifier") to `sub`. Not verified by us.
- Type **Redirect URL** exactly as it is on the card, with the `/` at the end.
- Start with PKCE on. When the sign-in fails with `PKCE S256 required`, switch **Require PKCE** off on the card.
- Whether a new person gets an account, and in which team, is set in Portainer.

### Rancher

- Turn on **Enable PKCE (S256)**.
- Look for settings that choose the claim for the user name or the email, and do not let them decide which account a person gets. Give rights to groups. Not verified by us.
- Who gets in without a matching group depends on the site access setting of Rancher. Not verified by us.

## Troubleshooting

| What you see | Cause and fix |
| --- | --- |
| A page with `invalid client_id or redirect_uri` | The client ID is wrong, the client was deleted, or the redirect address is not on the card character by character. It also appears after a change of the application's address: enter the new addresses. |
| `redirect_uri must start with …` when you save the card | An address is not on the application's current address. |
| `apps domain is not configured`, or a message that the pool has no apps domain | Set the apps domain of the pool first. |
| **This sign-in has expired** | More than 10 minutes passed, or the page was opened twice. Start again from the application. |
| **The address of this application has changed in Werbot** | It changed during the sign-in. Enter the [new redirect addresses](#redirect-addresses) and start again from the application. |
| `invalid_request`, `PKCE S256 required` | The application sent no PKCE value. Turn PKCE on there, or [off on the card](#pkce). |
| `invalid_scope`, or `invalid_request` without the text about PKCE | The scope `openid` is missing, or the application sends no scope at all. Enter `openid email profile groups`. |
| `invalid_client` | The secret is wrong or was rotated. Enter the current one, or rotate again. |
| `invalid_grant` | The code was used twice or is too old, or the person was disabled in the meantime. Start again. |
| `invalid_target` | The application sends the parameter `resource`. Turn it off there. |
| `access_denied` | The person may not open the resource. Check the binding, locks and rules. |
| `403` from the gateway when the application opens or on the way back | Usually an MFA rule. The person steps up in Werbot and opens the application again. |
| `405` from `/oauth/token` | The application asks for the tokens with `GET`. Werbot answers only `POST` there, because a `GET` puts the client secret into the address. Change the method in the application. |
| `429` from `/oauth/token` | One address may send 60 token requests a minute, and all people of an application come from the address of its server. Wait a minute. This can happen when everybody signs in at the same time. |
| The application says that the token has expired or is not valid yet | The clock of its server is wrong. |

## Audit

| Event | When | Data |
| --- | --- | --- |
| `idp.oidc.login` | A sign-in was approved | `client_id`, `resource_id` |
| `idp.client.create`, `idp.client.update` | A client was created or changed | `client_id`, `resource_id`, `pkce`, `redirect_uris` |
| `idp.client.rotate_secret`, `idp.client.delete` | A secret was rotated, a client deleted | `client_id`, `resource_id` |

No event contains a secret, a code or a token. A refused sign-in writes no event.
