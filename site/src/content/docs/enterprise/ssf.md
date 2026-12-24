---
title: Shared Signals
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise receives security events from an identity provider over the OpenID Shared Signals Framework (SSF 1.0): CAEP and RISC events in Security Event Tokens (SETs, RFC 8417). An event can end a member's sessions or disable the membership within seconds, without waiting for the [hourly check](/sso/#hourly-check-and-cli-renewal). It needs a [license](/enterprise/license/) with the feature `ssf`.

The IdP is the transmitter, Werbot the receiver. The connection is a stream: Werbot creates it at the transmitter through the transmitter's stream API.

## Events and actions

| Event | What Werbot does |
| --- | --- |
| CAEP `session-revoked` | Ends the member's cookie and CLI sessions and asks the gateways to end the open SSH sessions. A session still starting at that moment, and a new channel of a connection opened before it, are refused; a new login or connection works ([sso.md](/sso/#disabling-a-member)). |
| CAEP `credential-change` | The same as `session-revoked`. |
| RISC `account-disabled` | Disables the membership with the reason `ssf`, as [SCIM deactivation](/enterprise/scim/#users) does. |
| RISC `account-purged` | The same as `account-disabled`. The member stays, disabled. |
| RISC `account-enabled` | Enables the membership again, whatever disabled it (SCIM, the hourly check or an earlier event). |

Other event types are ignored. Each applied event is audited as `ssf.event` with the type, the subject format and the result: `applied`, `unresolved` (no single member matches the subject) or `rejected` (the last enabled owner, who is never disabled, and an `account-enabled` that the plan or the state of the organization does not allow). A rejected event is final. An `account-enabled` that came while the organization was suspended or waited for its deletion is not made up for later: once the organization is active again, an admin enables that person on the Members page. A disable is audited as `member.deprovision` with the source `ssf:<stream id>`.

## Subjects

Werbot finds the member an event is about by the `sub_id` of the SET, or by the `subject` of the event when there is no `sub_id`:

| Format | Matches |
| --- | --- |
| `email` | The member of the organization with that email, case-insensitive. |
| `iss_sub` | The member linked to an [OpenID Connect provider](/sso/) of that issuer with that subject, else the one member linked by that subject to a SAML or LDAP provider. |
| `complex` | Its `user` member, in one of the formats above. |

A subject that matches no member, or more than one, changes nothing (`unresolved`).

## Push or poll

- **Push** (RFC 8935): the transmitter posts each SET to the push endpoint of the stream, `https://<your Werbot>/api/ee/ssf/<stream id>`, with the stream's own bearer token. Werbot makes that token when it creates the stream and hands it only to the transmitter. Events arrive within seconds.
- **Poll** (RFC 8936): Werbot asks the transmitter for SETs every 30 seconds, at most 10 requests of 100 SETs per stream and run, and acknowledges the applied ones. Use it when the transmitter cannot reach Werbot.

## Add a stream

Managing identity providers, SCIM tokens and Shared Signals streams is owner-equivalent: through a stream a transmitter can disable or enable any member, owners included, except the last enabled owner. So only owners add or delete streams; admins list and verify them.

Open **Organization, Shared Signals** (owners; changes ask for your second factor again if you have one) and press **Add stream**:

| Field | What to enter |
| --- | --- |
| **Name** | A name for the stream, unique in the organization. |
| **Transmitter issuer** | The https URL of the transmitter. Werbot reads `/.well-known/ssf-configuration` there (SSF 1.0 §7.2). |
| **Delivery** | Push or poll. The transmitter must support it. |
| **Transmitter API token** | The bearer token of the transmitter's stream API. It is stored encrypted and never shown again. |
| **Events** | The event types to ask for; all five by default. |

Werbot reads the transmitter configuration, creates the stream there and stores it. The configuration, the JWKS, the stream API and the poll endpoint must be https URLs; Werbot calls them only through its outbound HTTP guard, which refuses private and loopback addresses. An issuer that is no https URL is refused with `issuer must be an https URL`.

**Verify** asks the transmitter for a verification event. The stream shows **Verified** once that event arrives, **Failing** while polls fail (the tooltip names the error class), **Not verified** before. **Delete stream** deletes the stream at the transmitter and in Werbot. When the transmitter does not confirm, the stream is still deleted in Werbot and stops being trusted; delete it at the transmitter too.

## Okta

Okta transmits the CAEP events `session-revoked` and `credential-change` over push. In the Okta admin console, add an app integration for Werbot and grant it the Okta API scopes `ssf.manage` and `ssf.read` (Okta: *Configure a shared signal transmitter*). Then add a stream in Werbot:

- **Transmitter issuer**: your Okta org URL, for example `https://example.okta.com`.
- **Delivery**: push.
- **Transmitter API token**: an access token Okta issues to that app (client credentials) with both scopes.

Werbot keeps the token as given and does not renew it. Okta issues these access tokens for 1 hour, so **Verify** works only in the first hour after you add the stream. Delivery keeps working after that: Okta pushes with the stream's own token. **Delete stream** after that hour deletes the stream in Werbot only; delete it at Okta through the Okta SSF API or console. To verify again later, delete the stream in Werbot and at Okta, then add it again with a new access token. Okta events end sessions only: to disable members, use [SCIM](/enterprise/scim/#okta) too.

## SET checks

Werbot applies a SET only when all of these hold; otherwise it refuses the SET with the RFC 8935 error code:

- `typ` is `secevent+jwt`; no `crit` header.
- `alg` is `RS256` or `ES256`, and a key of the transmitter's JWKS with that `kid` verifies the signature. An unknown `kid` makes Werbot read the JWKS once more.
- `iss` is the issuer of the stream.
- `aud` is the push endpoint URL of the stream or the audience the transmitter gave the stream.
- `iat` is at most 5 minutes old for push, 7 days for poll, and at most 1 minute ahead of Werbot's clock.
- `jti` is present and new: Werbot remembers each `jti` of a stream for 7 days, so a SET sent twice applies once.

A push without the stream's own bearer token gets one answer, `401`, whether the stream is unknown, a poll stream or the token is wrong, so nothing about the stream leaks. Werbot logs a failed push with the method, the route, the status and the error: never a token, a key or a SET.

## When the transmitter is down

Nothing is revoked while no event arrives. A poll stream turns **Failing** and Werbot keeps polling every 30 seconds; once the transmitter answers, the stream is **Verified** or **Not verified** again and the missed events arrive, as long as they are at most 7 days old. A push stream gets the events the transmitter retries.

When the transmitter's JWKS cannot be fetched, Werbot keeps trusting the last good keys for at most 24 hours after the last successful fetch. After that the stream refuses SETs: a push gets `500`, so the transmitter retries, and polls fail, until a fetch succeeds again.

When other work holds the locks of the member for too long, a push gets `503` with `Retry-After`. The event is not accepted and nothing has changed: the transmitter sends it again.

SCIM and the hourly check keep disabling members meanwhile ([failure modes](/failure-modes/)).

## License

- Without the feature `ssf`, the push endpoint answers `403` and polling stops; the streams stay in the database.
- After the [grace period](/enterprise/license/#states), the streams keep receiving events. With the license expired, objects may be disabled or deleted; nothing may be created, changed or re-enabled. Streams can be deleted but not added until a renewed license is uploaded.
