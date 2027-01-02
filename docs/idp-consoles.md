# Open cloud consoles with Werbot

People can open the Google Cloud console and the Azure portal from Werbot and are signed in there with their Werbot account. Werbot is the identity provider (IdP) of the cloud, and the two talk SAML 2.0. Who may open which console is decided in Werbot. What the person may do in the cloud is decided in the cloud.

Applications that you publish through a gateway sign people in with OpenID Connect: [idp.md](idp.md). To let people sign in to Werbot itself with Google or Microsoft, read [sso.md](sso.md).

We have not tried this page with a real cloud yet. The addresses and limits come from the documentation of Google and Microsoft. "Not verified by us" marks what we could not confirm there either. Test the sign-in with one account before you announce it.

## Terms

| Term | Meaning |
| --- | --- |
| Console | A resource of type `gcp_console` or `azure_portal`. It has no gateway, no credential and no recording: the browser goes to the cloud directly. |
| Service provider (SP) | The cloud, seen from Werbot. |
| Entity ID | The name of a side in SAML. Werbot has one for each organization, and each cloud has its own. |
| ACS URL | The address of the cloud that receives the sign-in. |
| Assertion | A signed note from Werbot to the cloud: this is the person, these are their groups. |
| Metadata | A public document with the entity ID, the sign-in URL and the signing certificate of your organization. |
| RelayState | A value that the cloud sends with a request and gets back unchanged. |

## Before you start

- You are an owner or an admin. Only an owner changes the signing key.
- With a second factor, Werbot asks for it when you create a console and when you change its addresses, NameID format, attributes or tenant. A new name or new labels need none ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).
- For Azure every person needs a [verified email](#consoles-that-need-a-verified-email) in Werbot. Without SMTP on the server many cannot get one.
- `WERBOT_PUBLIC_URL` is an `https://` address that the browsers of your users reach. The SAML addresses are below it, at `/saml/<organization id>/`. With a [separate web UI](web.md) they still begin with `WERBOT_PUBLIC_URL`, not with the address of the UI. `werbot-server web` passes this path on to the server, so the load balancer of `WERBOT_PUBLIC_URL` may send it to either of them.
- A new `WERBOT_PUBLIC_URL` changes the entity ID and the sign-in URL. Set up every cloud again after such a change.
- The clock of the server is right. An assertion is valid from one minute before it is made until five minutes after.
- The cloud keeps an administrator who can sign in without Werbot.

## Set up Google Cloud

Google calls this Workforce Identity Federation. You need a workforce identity pool with a SAML provider in it.

1. **Names.** Choose the ID of the pool and the ID of the provider. The addresses of the provider follow from them:

   | Field | Value |
   | --- | --- |
   | **SP entity ID** | `https://iam.googleapis.com/locations/global/workforcePools/<pool>/providers/<provider>` |
   | **ACS URL** | `https://auth.cloud.google/signin-callback/locations/global/workforcePools/<pool>/providers/<provider>` |

2. **Resource.** In Werbot create a resource of type **Google Cloud** (`gcp_console`) and enter both addresses. Leave **NameID format** on **Persistent (user ID)** and **Attributes** empty: Werbot then sends `email` and `groups`.
3. **Metadata.** Open the resource, tab **Settings**, card **SAML identity provider**, and save the document behind **Open metadata**. The first look at this card makes the signing key. Before that the metadata address answers `404`.
4. **Provider.** In Google Cloud create the pool and the SAML provider with the names from step 1, and give the provider the metadata. The form for this at Google is not verified by us.
5. **Attribute mapping.** Map `google.subject` to `assertion.subject`. This is the Werbot user ID, which never changes. Do not map it to the email ([why](#which-account-a-person-gets)). Map `google.groups` to `assertion.attributes['groups']` if you give rights to groups. The two expressions are not verified by us.
6. **Rights.** Give roles in Google Cloud to the groups or persons of the pool. Without a role a person signs in and sees nothing. Not verified by us.
7. **Access.** In Werbot give people or teams a binding on the tab **Access** of the resource.
8. **Test.** Press **Open console** on the dashboard.

Google refuses a sign-in with more than 400 groups. Werbot sends all teams of the person. Some Google Cloud products do not work with such accounts; Google keeps a list. Not verified by us.

## Set up Azure

Microsoft calls this federation with a SAML identity provider for guests (B2B direct federation, in the external identities of Microsoft Entra ID). People use the portal as guests of your tenant.

1. **Resource.** In Werbot create a resource of type **Azure Portal** (`azure_portal`). Enter the tenant ID, or a domain of the tenant, in **Tenant ID or domain**.
2. **SP entity ID.** With a tenant ID leave it empty: Werbot uses `https://login.microsoftonline.com/<tenant ID>/`. With a domain you have to enter it. A federation that was set up long ago can still use `urn:federation:MicrosoftOnline`; enter that value then. If Microsoft refuses the default for a new federation, try it too. Which of the two works is not verified by us.
3. **ACS URL, attributes.** Leave them empty. Werbot uses `https://login.microsoftonline.com/login.srf` and sends the email as `http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress`. Leave **NameID format** on **Persistent (user ID)**.
4. **Federation.** In Microsoft Entra ID add a SAML identity provider for the email domain of your people. Take the values from the card **SAML identity provider** of the resource, tab **Settings**. The names of the fields at Microsoft are not verified by us:

   | Microsoft asks for | Enter |
   | --- | --- |
   | Issuer URI | **Entity ID** |
   | Passive authentication endpoint | **Sign-in URL** |
   | Certificate | **Signing certificate** |
   | Metadata URL | **Metadata URL** |

5. **Guests.** Invite each person as a guest with the email they have in Werbot, and give the guest rights in Azure. The email must be [verified](#consoles-that-need-a-verified-email) in Werbot, or the console does not open. What else a guest has to do the first time is not verified by us.
6. **Access.** In Werbot give people or teams a binding on the tab **Access**. Read [which account a person gets](#which-account-a-person-gets) first.
7. **Test.** Press **Open console** on the dashboard.

For Azure the button only opens `https://portal.azure.com/<tenant>`. Microsoft then asks Werbot for the sign-in, and the browser comes back to Werbot for a moment. That the portal starts this by itself is not verified by us.

When you change the tenant ID, the form clears an SP entity ID that names the old tenant. The API refuses such a change: send the field empty.

## What the cloud receives

| Value | Content |
| --- | --- |
| NameID | The Werbot user ID, with the formats **Persistent** and **Unspecified**. With **Email address** the email, and then the console opens only with a [verified](#consoles-that-need-a-verified-email) one. |
| Attributes | The names you enter, one `name = source` in a line, up to 16. Sources are `email`, `name`, `groups` (the names of the person's teams), `user_id` and `org_id`. An attribute without a value is left out. For Azure the `emailaddress` claim takes only the source `email`. |
| Sign-in time (`AuthnInstant`) | When the person signed in to Werbot, not when they opened the console. A cloud with a limit for the age of a sign-in can refuse until the person signs out of Werbot and in again. Whether Google or Microsoft have such a limit is not verified by us. |

- Werbot signs the assertion, not the response around it, with RSA and SHA-256. It is not encrypted. That Google accepts this signature and the five minutes is not verified by us.
- The browser carries the assertion to the cloud in a form, never in an address.
- Werbot sends it only to the ACS URL of the resource. A request from the cloud cannot name another one.
- `ForceAuthn` in a request is ignored: Werbot does not ask the person to sign in again.
- There is no single logout.

### Which account a person gets

The user ID never changes. The email and the name are what the person wrote in their Werbot profile. Nobody checks the name. Werbot refuses an email that another Werbot user has, and a changed email is unverified until the person proves it.

- **Both clouds:** never send `name` under an attribute by which the cloud recognizes a person. A member can write the email of another Werbot user into their name, the owner's too. Werbot refuses this only for the `emailaddress` claim of Azure. It cannot check other claim names, or the attribute mapping that you make at Google.
- **Google Cloud:** use the user ID for `google.subject`, and give rights to persons by it or to groups. Never use the email or the name for rights: with **Persistent** or **Unspecified** the console opens with an unverified email too and sends it in the attribute `email`.
- **Azure:** Werbot tells Microsoft the email, in the `emailaddress` claim. How far Microsoft goes by it is not verified by us, so assume that the email alone decides which guest a person is. This is why the console opens only with a verified email. Werbot believes any email that a SAML or LDAP connector returns, so whoever manages that directory decides which guest a person is. A verification stays until the email changes: remove the member and the guest when somebody leaves. Give bindings, and rights to guests, only as far as people need them.
- A team name is a right too, when the cloud gives rights to it. Teams and their members are changed by owners and admins, and by the claims mapping or directory of your own IdP ([sso.md](sso.md#claims-mapping)).

### Consoles that need a verified email

An `azure_portal` console needs one always, a `gcp_console` only with the NameID format **Email address**. Without it the console does not open: `your email is not verified: use "Forgot password?" on the sign-in page once, or sign in through an identity provider that verifies it`.

| Person | Verified? | What to do |
| --- | --- | --- |
| Accepted an invitation sent to this email with v1.2.0 or later | Yes | Nothing. |
| Signs in through SAML or LDAP, or through an OpenID Connect provider that sends `email_verified: true`, with the same email | Yes, from that sign-in on | Nothing. |
| Has a password and is not verified: made the installation at the first setup, changed the email, or has an account from before v1.2.0 | No | Use **Forgot password?** on the sign-in page once and set a password through the mail. This ends all browser and CLI sessions of the person. |
| Has no password: created by SCIM or at the first sign-in through an identity provider | Only by the sign-in above | Sign in through a provider that vouches for the email. Such a person gets no reset mail. Microsoft Entra ID sends no `email_verified` over OpenID Connect: use a SAML provider for it. |

Without SMTP the server sends no mail, so neither an invitation nor a reset can verify an email. Set up SMTP ([configuration.md](configuration.md)) or a provider that vouches. There is no command and no button to mark an email as verified.

## What opening a console checks

No gateway follows a console, so Werbot checks everything at the moment of opening. A person who is not signed in to Werbot signs in first and then continues.

| Rule | What happens |
| --- | --- |
| Membership, bindings, grants, locks, custom policies (action `gcp_console.connect` or `azure_portal.connect`) | The console opens only when they allow it. Otherwise it looks as if it did not exist. An owner or admin needs a binding too. |
| Network, country and schedule rules of the resource | They hold when the console opens, and only then: an open console goes on when the hours end. Set them on the tab **Rules** of the resource. |
| Access requests | Opening a console creates no request. Ask for access first ([jit.md](jit.md#access-requests)). |
| [MFA rules](mfa.md#mfa-rules) | The factor must belong to this browser session and be as fresh and strong as the rule says. Otherwise the step-up dialog opens and the console opens after it. A recovery code does not count. A rule for passkeys only needs a step-up with a passkey: a code from an app is refused. |
| Required modules of Enterprise, for example session moderation | They need a gateway session, which a console does not have. The console does not open: `a required module cannot apply to a console`. Session moderation and personal data masking go by the resource and the person: a rule closes only the consoles it picks, for the people it covers. A masking rule for agents only closes none. |
| Verified email | Azure, and any console with the NameID format **Email address**: see [above](#consoles-that-need-a-verified-email). |
| Command rules, approvals, masking, recording, session limits | They have no effect. Use the audit log of the cloud to see what a person did there. |
| CLI tokens, AI agents | They cannot open a console. It takes a browser session. Not even a custom policy that permits it to an agent changes this; the agent then only sees the console in its list. |

## What Werbot cannot end

The cloud decides how long its session lasts. A lock, a grant that ends, a removed binding or a removed member stops the next opening. It does not end a console that is already open. Signing out of Werbot does not either.

- Set a short session in the cloud: the session duration of the workforce pool at Google, the sign-in frequency in Conditional Access at Microsoft. Both names are not verified by us.
- To cut somebody off at once, end their session or take away their rights in the cloud as well.

## Change the signing key

One key signs for all consoles of the organization. Its certificate is valid for ten years; the card shows the date. Change the key before that date, or when it may have leaked. Only an owner sees the buttons, and with a second factor Werbot asks for it ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)).

1. Press **New signing key**. The card shows a **Next certificate**, and the metadata list both. The old key goes on signing, so nothing changes for users. If a next key was waiting already, the new one replaces it.
2. Give the next certificate to every cloud: load the metadata again or add the certificate. Google takes up to three signing keys. Whether Microsoft takes two certificates at once is not verified by us. If it does not, do this step for Azure right before step 4.
3. Compare the SHA-256 value on the card with the certificate that you gave to the cloud.
4. Press **Use the new key**. The next key signs from now on.
5. Open each console once, then remove the old certificate in the cloud.

In step 4 Werbot promotes only the certificate that the card shows. When another owner has made a new key meanwhile, the card says **Another next key took its place** and changes nothing: start again at step 2 with the new certificate. The API works the same way: `RotateSAMLKey` with `promote` takes in `next_cert_pem` the certificate that you read and gave to the clouds. Do not read it again just before the call. A mismatch is refused with `another next key waits`.

The old certificate leaves the metadata at once. A sign-in that Werbot signed just before can then be refused if the cloud reads the metadata again. Open the console again.

**When a key has leaked,** the change in Werbot alone does not help: the cloud accepts the old key until you remove its certificate there. Do all five steps without a pause. If you cannot, remove the old certificate in the cloud first; nobody can open the console until the new one is there. Begin at step 1 also when a next key is waiting already: it may have leaked too, and step 1 replaces it.

The private keys are sealed with `WERBOT_SECRET_KEY` in the database. No API returns them.

## Troubleshooting

| What you see | Cause and fix |
| --- | --- |
| `404 page not found` at the metadata address | The organization has no key yet, or the ID in the address is wrong. Open the card **SAML identity provider** once and copy the address from there. |
| `unknown service provider` (404) when the sign-in starts in the cloud | No console matches, or more than one: see [below](#unknown-service-provider). |
| `invalid SAML request` (400) | The request cannot be read, is larger than 64 KiB, or its RelayState is longer than 2048 bytes or not plain ASCII. |
| **The console does not exist or you have no access to it.** | The person has no binding or grant, or a lock or rule refuses them. Or your Werbot session is in another organization. |
| **This console needs a fresh second factor**, also after a step-up | The rule accepts only a passkey. Step up with one. The API answers `mfa required`. |
| **You were sent to the console from here. Retry to open it again.** | You came back to the page of Werbot, for example with the Back button. Press **Retry**, or start again from the dashboard. |
| `a required module cannot apply to a console` | A rule of session moderation or personal data masking covers this console and person: take the console out of the rule. |
| `a value of the sign-in, such as a name or team name, has a character that SAML does not allow` | A control character in the name, the email or a team name. Correct the profile or rename the team. Until then this person cannot open the console. |
| `user has no email` | The console needs an email and the user has none. |
| `your email is not verified: use "Forgot password?" on the sign-in page once, or sign in through an identity provider that verifies it` | The console goes by the email, and the person has not proved it yet: see [what to do](#consoles-that-need-a-verified-email). People without a password get no reset mail. |
| `mfa required` when a script creates or changes a console | The change needs a fresh second factor ([mfa.md](mfa.md#fresh-mfa-for-admin-actions)). |
| `resource type gcp_console does not use a gateway` | A script sent a `gateway_id`. Leave it empty. |
| The cloud shows an error after Werbot has sent the person there | Check in this order: the certificate in the cloud, the SP entity ID, the clock of the server, the number of groups at Google, the guest and their email at Azure. |

### unknown service provider

Werbot gives one answer for all of these, and writes nothing to its log, because anybody on the internet can cause it:

- The organization ID in the sign-in URL is wrong.
- The entity ID in the request is not the **SP entity ID** of a console, character by character. A missing `/` at the end is enough.
- The request names an ACS URL that is not the one of that console.
- Several consoles have the same SP entity ID and ACS URL. Werbot cannot tell which one is meant. When the request names no ACS URL, the same SP entity ID is enough.

The form warns when both the SP entity ID and the ACS URL are the same. Two Azure consoles like this cannot be opened at all, because each Azure sign-in starts at Microsoft. It happens when you add the same tenant twice, and with several old federations that share `urn:federation:MicrosoftOnline`. Keep one console, or, if the federation at Microsoft allows it, use the entity ID with the tenant ID. Two such Google consoles still open from Werbot, but not from Google.

## Audit

| Event | When | Data |
| --- | --- | --- |
| `idp.saml.assertion` | Werbot signed a sign-in to a console | `sp` (the SP entity ID), `acs_url` (the ACS URL of the resource, where the sign-in was sent), `resource_id` |
| `idp.saml_key.rotate` | An owner made the next key or put it to use | `stage` (`next` or `promote`), `cert_sha256`, `key_id` (the key that seals the private key) |

`idp.saml.assertion` does not say whether the cloud accepted the sign-in. The button for Azure writes no event of its own; the sign-in that follows does. A refused opening writes no event. No event or log line contains an assertion or a private key.
