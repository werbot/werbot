---
title: SAML
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise signs users in through a SAML 2.0 identity provider (IdP) such as Keycloak, Microsoft Entra ID, Okta or AD FS. It needs a [license](/enterprise/license/) with the feature `saml`. SAML users share the sign-in rules of OpenID Connect: [linking and new members](/sso/#provisioning-and-linking), the [claims mapping](/sso/#claims-mapping) and the cookie session.

Werbot is the service provider (SP). Sign-in always starts at Werbot (SP-initiated): the user presses **Sign in with {name}** on the login page, Werbot sends a signed request to the IdP, and the IdP posts the answer back to Werbot.

## Before you start

- Set `WERBOT_WEB_URL` (or `WERBOT_PUBLIC_URL`) to the https address users open ([configuration](/configuration/)). The SP addresses below are built from it.
- Use https for the web UI. The IdP posts its answer from another site; the browser sends the Werbot cookie of the pending sign-in with that post only when the cookie is `SameSite=None; Secure`, which Werbot sets for an https web URL. With an http web URL the cookie is `SameSite=Lax` and browsers drop it on the post, so sign-in fails.

## Add the IdP in Werbot

Open **People, Single sign-on**, tab **SAML** (owners change providers and are asked for their second factor again if they have one; admins see them read only) and press **New provider**:

| Field | What to enter |
| --- | --- |
| **Name** | The text of the login button: **Sign in with {name}**. |
| **Metadata URL** or **Metadata file** | The IdP metadata: an https URL that Werbot reads now and again every day, or an XML file (at most 256 KiB) that you upload again when the IdP changes its keys. |
| **Groups attribute** | The assertion attribute with the user's groups. Empty means `groups`. |
| **Enabled** | Off hides the button and refuses sign-ins that are under way. |
| **Create a member on first sign-in** | A user whose email matches no member becomes a new member. In a cloud only under a [verified domain](/sso/#verified-domains). Off: only linked users and members with that email can sign in. |
| **Claim mapping** | Rules from attributes to teams and roles, as for [OpenID Connect](/sso/#claims-mapping). |

The metadata must hold one `EntityDescriptor` with an `IDPSSODescriptor`, an https `SingleSignOnService` with the HTTP-Redirect binding and at least one signing certificate that is valid now. **Test connection** reads the metadata again and shows how many signing certificates it has and when the first one expires.

After you save, the provider shows what to register at the IdP:

| Value | Where it goes |
| --- | --- |
| **SP entity ID and metadata URL**: `<web URL>/api/ee/sso/saml/<id>/metadata` | The entity ID (audience) of Werbot at the IdP. The address also serves the SP metadata, which many IdPs can import. |
| **ACS URL**: `<web URL>/api/sso/saml/callback` | The assertion consumer service (reply URL), HTTP-POST binding. |
| **SP signing certificate** | Werbot signs every request with this RSA-2048 key (RSA-SHA256, HTTP-Redirect binding). Give it to the IdP if the IdP checks request signatures. It is valid for 10 years. |

## Set up the IdP

Every IdP needs the SP entity ID, the ACS URL, a signed response or assertion, and these attributes:

- **NameID**: a stable ID of the user. Persistent, unspecified, username or email formats work; a transient NameID is refused, because it changes at every sign-in.
- **Email**: the attribute `email`, `mail`, `urn:oid:0.9.2342.19200300.100.1.3` or `http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress`, or a NameID of the email format. Werbot treats it as verified: it links the user to the member with that email.
- **Name** (optional): `name`, `displayName` or `cn`.
- **Groups** (for the mapping): the attribute set in **Groups attribute**, one value per group.

### Keycloak

1. Create a client with the protocol **SAML**. **Client ID**: the SP entity ID. **Valid redirect URIs** and **Assertion Consumer Service POST Binding URL**: the ACS URL.
2. **Signature and encryption**: turn on **Sign documents** and **Sign assertions** (RSA_SHA256). **Keys**: keep **Client signature required** on and import the SP signing certificate.
3. **Name ID format**: `username` (or `email`, or `persistent`), with **Force name ID format** on.
4. Add mappers: **User Property** `email` to the SAML attribute `email`, and **Group list** to `groups` (with **Full group path** on, the groups are `/ops`, `/admins`).
5. Metadata URL in Werbot: `https://<keycloak>/realms/<realm>/protocol/saml/descriptor`.

### Microsoft Entra ID

1. **Enterprise applications, New application, Create your own application**, then **Single sign-on, SAML**.
2. **Identifier (Entity ID)**: the SP entity ID. **Reply URL**: the ACS URL.
3. **Attributes and claims**: the email claim `http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress` is there by default. Add a group claim and set **Groups attribute** in Werbot to its name (by default `http://schemas.microsoft.com/ws/2008/06/identity/claims/groups`). Entra sends group object IDs: map those, or choose another source attribute in the claim settings.
4. Metadata URL in Werbot: the **App Federation Metadata Url**.

### Okta

1. **Applications, Create App Integration, SAML 2.0**.
2. **Single sign-on URL**: the ACS URL (also the recipient and destination URL). **Audience URI (SP Entity ID)**: the SP entity ID. **Name ID format**: `Persistent` or `EmailAddress`.
3. **Attribute statements**: `email` from `user.email`. **Group attribute statements**: `groups` with a filter of the groups Werbot maps.
4. To have Okta check request signatures, upload the SP signing certificate under **Signature Certificate**.
5. Metadata URL in Werbot: the **Metadata URL** of the **Sign On** tab.

### AD FS

1. **Add Relying Party Trust**: import the SP metadata from the SP entity ID URL, or enter the SP entity ID as the identifier and the ACS URL as the **SAML 2.0 WebSSO** endpoint.
2. Claim rules: send the LDAP attribute **E-Mail-Addresses** as **E-Mail Address** and **Token-Groups - Unqualified Names** as **Group**; set **Groups attribute** in Werbot to `http://schemas.xmlsoap.org/claims/Group`. Add a NameID rule with the persistent or email format.
3. Metadata URL in Werbot: `https://<adfs>/FederationMetadata/2007-06/FederationMetadata.xml`.

## What Werbot checks

Werbot refuses the answer, and the login page shows "Sign-in with the identity provider failed.", unless all of these hold:

- The response or its assertion is signed by a signing certificate of the stored metadata that is valid now.
- The response holds exactly one assertion, not encrypted, and is at most 256 KiB.
- The audience is the SP entity ID; the destination and the recipient are the ACS URL.
- The answer is for a request this browser started less than 10 minutes ago, and that request was not used before. Answers the IdP sends without a request (IdP-initiated) are refused.
- The assertion is valid now, with 60 seconds of clock skew on both ends, and was not used before.
- The NameID is not transient.

A refused answer leaves running sessions alone. Werbot logs only the reason, never the answer, and asks no second factor after a SAML sign-in, as for OpenID Connect; admin actions still ask for a fresh second factor.

## Certificate rotation

Werbot trusts every signing certificate the metadata lists while it is valid, so the IdP can publish the next certificate before it switches. An expired certificate never verifies.

- **Metadata URL**: Werbot reads it every 24 hours and stores new certificates and a new SSO URL (audit `ee_idp.update` with `fields`). A metadata document with another entity ID, or a failed fetch, changes nothing.
- **Metadata file**: upload the new metadata before the IdP switches keys.

With more than one certificate in the metadata, the IdP must put its certificate (`KeyInfo`, `X509Certificate`) in each signature; otherwise Werbot cannot tell which certificate signed and refuses the answer. Check this at the IdP before it publishes a second certificate.

## Groups and access over time

SAML has no back channel. The mapping runs at each sign-in only: a user removed from a group at the IdP keeps the team until the next SAML sign-in, and a user disabled at the IdP keeps the running sessions until they expire. To end access at once, lock the user ([locks](/jit/#locks)) or remove the member. For directory users, an [LDAP provider](/enterprise/sso-ldap/) is rechecked about every hour.

## Trust in IdP addresses

Whoever controls the metadata controls who can sign in:

- Use the metadata URL the IdP publishes on its own https host. Werbot fetches it over https only (redirects too), checks the certificate against the system roots, waits at most 10 seconds and accepts only status 200 and at most 256 KiB.
- The IdP vouches for email addresses: a user it sends with the email of a member signs in as that member. Connect only IdPs you trust for the email domains of your members.
- Only owners change the settings, with a fresh second factor (an admin who changes a provider could sign in as an owner); admins read and test them; every change is audited (`ee_idp.create`, `ee_idp.update`, `ee_idp.delete`).

## License

- Without the feature `saml` in the license, the provider has no button, its start and metadata addresses answer `403` and the **SAML** tab says the license does not include SAML. When only the [plan of the organization](/enterprise/#organizations-and-plans) lacks it, both addresses answer `404`, as for an unknown provider. Settings and links stay in the database.
- After the [grace period](/enterprise/license/#states), sign-in keeps working and the metadata is still refreshed. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. A provider can be turned off (**Turn off**) or deleted until a renewed license is uploaded.

## Limits

- Only SP-initiated sign-in; no IdP-initiated sign-in and no single logout.
- No encrypted assertions.
- Entra ID puts at most 150 groups into a SAML token; for more it sends a link to Microsoft Graph instead, which Werbot does not follow. Filter the group claim to the groups Werbot maps.
- Metadata with several entities (`EntitiesDescriptor`) is refused: use the metadata of one IdP.
