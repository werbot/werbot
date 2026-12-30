---
title: SCIM provisioning
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise lets an identity provider create, update and deactivate members and map its groups to teams over SCIM 2.0 (RFC 7643, RFC 7644). It needs a [license](/enterprise/license/) with the feature `scim`. Tested against the request formats of Microsoft Entra ID and Okta.

SCIM is the fast way off: when the IdP deactivates a user, Werbot disables the membership at once and ends the user's open SSH sessions. The target from the IdP request to the cut is 5 seconds.

## The token

One SCIM token serves an organization, and it is bound to one identity provider of the organization: an [OpenID Connect](/sso/) or a [SAML](/enterprise/sso-saml/) provider. Its [claims mapping](/sso/#claims-mapping) gives the SCIM users their roles.

Managing identity providers, SCIM tokens and Shared Signals streams is owner-equivalent: through them one could disable or enable any member, owners included, except the last enabled owner. So only owners change them; admins see them read only.

Open **Organization, SCIM provisioning** (owners; the rotation asks for your second factor again if you have one):

1. Pick the **Identity provider** and press **Rotate token**, then confirm.
2. Copy the token from the dialog. It starts with `scim_` and is shown only once: Werbot stores only its hash.
3. Copy the **SCIM base URL**: `https://<your Werbot>/api/ee/scim/v2`.

A new rotation on the same provider keeps the previous token working for 24 hours, so the IdP can be updated without a gap; the page shows until when. A rotation to another provider ends the previous token at once. Werbot never logs or audits a token; the audit event `scim.token.rotate` names only the provider.

**Delete token** ends the current and the previous token at once (audit `scim.token.delete`); SCIM requests with either answer `401` until a new token is rotated.

## Microsoft Entra ID

Bind the SCIM token to a [SAML provider](/enterprise/sso-saml/) for Entra, not to an Entra OpenID Connect provider. Entra sends no `email_verified`, so Werbot never links an Entra OpenID Connect sign-in to a SCIM user, and that user cannot sign in ([Linking](/sso/#provisioning-and-linking)). The SAML provider vouches for the email.

In the Entra admin center, open the enterprise application of Werbot, then **Provisioning**:

1. Set **Provisioning Mode** to **Automatic**.
2. **Tenant URL**: the SCIM base URL. **Secret Token**: the SCIM token. Press **Test Connection**, then save.
3. Keep the default attribute mappings: `userPrincipalName` to `userName`, `mail` to `emails[type eq "work"].value`, `mailNickname` to `externalId`; for groups, `objectId` to `externalId`.
4. Assign users and groups to the application and start provisioning.

Entra runs a provisioning cycle about every 40 minutes. To take a user off at once, open **Provision on demand** for that user after disabling it: the deactivation reaches Werbot within seconds. Werbot accepts the requests Entra sends without the feature flag `aadOptscim062020`, the string values `"True"` and `"False"` of `active` included, so the flag is not needed.

## Okta

In the Okta admin console, open the application of Werbot:

1. On **General**, enable **SCIM provisioning** (SCIM 2.0).
2. On **Provisioning, Integration**: **SCIM connector base URL** is the SCIM base URL, **Unique identifier field for users** is `userName`, **Authentication Mode** is **HTTP Header** with the SCIM token as the bearer token. Enable **Push New Users**, **Push Profile Updates** and **Push Groups**.
3. On **Provisioning, To App**, enable **Create Users**, **Update User Attributes** and **Deactivate Users**.
4. Push the groups that should become teams on **Push Groups**.

**Deactivate** in Okta sends `active` false and disables the membership. **Suspend** in Okta sends nothing over SCIM: to end the sessions of a suspended user, add a [Shared Signals](/enterprise/ssf/) stream, or deactivate the user.

## Users

- **Create**: `POST /Users` needs an email, in `emails` or as the `userName`. When a Werbot user has that email, Werbot links the SCIM user to it and adds the membership if there is none. An existing membership keeps its role. Without `active` in the body it also keeps its state: a member disabled by Shared Signals, the hourly check or an earlier SCIM deactivation stays disabled. With `active` the body sets the state: `true` enables the membership again, whatever disabled it, because the IdP decides. Otherwise Werbot creates the user, with the login from `userName`, and the membership with the role `member`. When that login is taken or reserved (`admin`, `administrator`, `root`), it gets a suffix: `admin-2`. Users are shared by the organizations of the installation, so SCIM links an existing user who is not yet a member only when the address is proved (an accepted invitation, a password reset), or the user has neither a password nor a membership in another organization, and then only when the organization verified the domain of the address, or the user belongs to no organization, is no instance admin and no other organization verified the domain. It creates no user under a domain that another organization verified. Any other case answers `409` and changes nothing; a password reset proves the address. An account without a password that another organization's provider signed up joins only by an invitation; when it holds an address you need, an instance admin deletes the account and SCIM provisions the person again ([Several organizations](/sso/#several-organizations)). In a cloud SCIM creates and links people only under a domain that the organization [verified](/sso/#verified-domains): any other address answers `403`, with or without an account, unless it belongs to a member. A new user has no password. It signs in through an identity provider of the organization: the token's provider, or another enabled provider that links it by a verified email ([linking](/sso/#provisioning-and-linking)).
- **Email and name** are set only when Werbot creates the user. Later changes from the IdP are kept and answered back to the IdP, but the user's email and name in Werbot stay: users are shared between organizations, and one organization's IdP must not take over an account.
- **Deactivate**: `active` false (`PUT`, `PATCH`, or `POST /Users` with the email of a member) or `DELETE /Users/{id}` disables the membership with the reason `scim`. A `PUT` without `active` keeps the state. The member stays, shown as **Disabled** on the Members page. When a member whom the provider already deactivated has been enabled again, by an owner, an admin or Shared Signals, `active` false does not disable the member: the person stays in until the provider sends `active` true and then false or deletes the user, or an owner or admin removes the member in Werbot. The audit log has `scim.user.deactivate.ignore` then, once and not for each repeated request.
- **Delete**: `DELETE /Users/{id}` also takes the user out of the SCIM groups of this provider, and a role that only these groups gave ends. When the provider creates the user again, it sends the groups again. Teams made in Werbot and groups of another provider stay. `active` false changes no group.
- **Reactivate**: `active` true enables the membership again, in `PUT`, `PATCH` or `POST /Users`.

Disabling a membership ([details](/sso/#disabling-a-member)) starts with a short step of its own that closes the access: from then on nothing lets the person in, and the open SSH sessions end. The rest follows in a second step: the cookie sessions end, the CLI sessions are revoked, grants and pending requests are revoked, agent runs the member sponsors end, and the audit has `member.deprovision` with the source `scim:<idp_id>`. A disabled member cannot sign in, and SSH keys, CLI certificates and refresh tokens stop working.

**Last owner.** The last enabled owner is never disabled: SCIM answers `400` `last owner cannot be disabled`. Keep a second owner who signs in with a password, outside the IdP.

## Groups and roles

- A SCIM group is a team of the same name. A team of that name made in Werbot is never taken over: the IdP gets `409` with `uniqueness`.
- SCIM adds and removes only the members it provisioned for the token's provider, through this token or an earlier one. Members added to the team in Werbot stay.
- Renaming the group renames the team; deleting the group deletes the team.
- Roles follow the role rules of the provider's claims mapping on its group claim (`groups` for OpenID Connect, the groups attribute for SAML), applied to the user's SCIM groups whenever the groups change. When any role rule of the provider uses another claim, SCIM sets no roles and the roles come from sign-in only. The role `owner` is never set or taken away by SCIM.

### Large groups

Werbot stores a request that changes a group as a whole or not at all, and gives it up to 60 seconds. After that the answer is `503` `busy: nothing has changed, send the request again`, and the group is as it was before.

Times measured for a group with all its people in one request, with the database on the same machine as the server and no other work on these people:

| People | The group gives no role | The group gives a role |
| --- | --- | --- |
| 1000 | 0.2 s | 0.3 s |
| 5000 | 0.9 s | 1.3 s |

It takes longer when the database is on another machine: Werbot looks up each person of the request in one round trip, so each millisecond of a round trip adds about 1 second for 1000 people (calculated, not measured). Teams and roles take a few round trips in all. It also takes longer while other work holds the same people.

When 60 seconds are not enough, the server log has a warning `scim: request given up` with `cut at the limit`, the time, the number of people in the request and the number in the group before. Sending the same request again helps only when other work was the cause. Otherwise assign smaller groups at the identity provider: split the large group into several. Each becomes a team of its own and needs the access that the team of the large group had; the claims mapping can give all of them the same role.

## What is supported

| Supported | Not supported |
| --- | --- |
| `/Users`, `/Groups`: `GET`, `POST`, `PUT`, `PATCH`, `DELETE` | `/Bulk` |
| Filters: `eq` terms joined by `and`, `members[value eq "…"]` | Other filter operators, `or`, `not` |
| Pagination: `startIndex`, `count` (at most 100 per page) | Sorting |
| `excludedAttributes` (for example `members`) | ETags, `/Me` |
| `/ServiceProviderConfig`, `/ResourceTypes`, `/Schemas` | |

Limits: 600 requests a minute per organization (`429` with `Retry-After` above it), bodies up to 1 MiB.

## Errors

| Answer | Meaning |
| --- | --- |
| `401` `invalid token` | No token, a wrong one, or a previous token past its 24 hours. |
| `403` `feature not licensed` | The license has no feature `scim`. |
| `400` with `invalidFilter`, `invalidPath`, `invalidSyntax` or `invalidValue` | A request Werbot cannot read; the detail names what. |
| `403` `organization is not active` | The organization is suspended or waits for its deletion: nobody is added, enabled or put into a group. A group request that also removes members is refused as a whole. After the organization is active again, run a full synchronization at the provider. |
| `403` `plan limit reached: active_humans` | The plan of the organization has no room to add or enable a member ([limits](/usage/#limits)). |
| `403` `the domain is not verified by the organization, verify it in Werbot or invite the person` | Only in a cloud: the address belongs to no member, and its domain is not verified. An owner or admin [verifies the domain](/sso/#verified-domains) or invites the person. The audit log has `member.create.deny`, at most 10 times an hour. |
| `409` `uniqueness` | The `userName`, the group name or the `externalId` is taken. A request that also deactivates the user has done that part, unless an owner or admin has enabled again in Werbot a user whom the provider already deactivated. |
| `409` `the user is being removed from the organization, finish the removal in Werbot first` | An owner or admin removed the member, and the removal is not finished, so the user cannot be created or activated. Press **Remove** again on the Members page. After that the user is unknown to SCIM (`404`), and the provider can create it again with `POST /Users`. |
| `429` `too many requests` | Over the rate limit; retry after `Retry-After` seconds. |
| `503` `busy` | Other work held the locks of the user for up to 10 seconds, during three tries of Werbot. Nothing has changed: a user to disable is still active. Send the request again after `Retry-After` seconds. When a request adds somebody who already has an account, Werbot waits at most half a second for each lock, so this answer comes sooner beside a change of a large group. A change of a group may also have taken longer than 60 seconds ([large groups](#large-groups)). |
| `503` `busy: the access of the user is closed, but the request is not finished` | The user is disabled and has no access any more; the rest waits for other work. The same request sent again finishes it. |

Werbot logs a failed request with its method, route, status and error: never the token or the body.

## License

- Without the feature `scim`, every SCIM request answers `403`; the token and the SCIM users stay in the database.
- After the [grace period](/enterprise/license/#states), SCIM keeps working. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. The token can be deleted but not rotated until a renewed license is uploaded.
