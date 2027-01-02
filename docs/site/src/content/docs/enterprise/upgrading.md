---
title: Upgrading
sidebar:
  badge:
    text: Enterprise
---

How to move between Community and Enterprise, what a license change does and in which order to upgrade `werbot-server-ee`. The core rules apply to both editions: back up first, servers before gateways, no downgrade of the schema ([Upgrading](/upgrading/)).

## Versions

`werbot-server-ee vX.Y.Z` is built on the core release `vX.Y.*` and follows the core versioning: a `1.x` release keeps the API compatible ([API stability](/enterprise/api-stability/)). Enterprise patch releases can come without a new core tag, so the patch numbers of `werbot-server-ee` and `werbot-server` may differ: the release notes of each Enterprise release name the core version it is built on. A move between the editions never runs an older core on the database: the schema does not go back ([Downgrade](/upgrading/#downgrade)). Read the core release notes of every release you pass ([Release notes](/upgrading/#release-notes)): they hold the migrations and the changes of behaviour for both editions.

## Community to Enterprise

1. Make a [backup](/upgrading/#backup).
2. Stop every server replica and `werbot-server web`.
3. Start, in their place, a `werbot-server-ee` release built on the running core version or a newer one (its release notes name it): `werbot-server-ee server` and `werbot-server-ee web` ([Install](/enterprise/install/)). With Docker Compose, add `docker-compose.ee.yaml` and run `docker compose -f docker-compose.yaml -f docker-compose.ee.yaml pull`, which also renews PostgreSQL, then the same with `up -d --wait`.
4. Upload the license ([License](/enterprise/license/#upload)).
5. Move the gateway pools whose sessions will use Enterprise modules to `werbot-server-ee gateway`, one instance at a time ([Gateways](/enterprise/install/#gateways)).

At its first start `werbot-server-ee` applies the migrations of every module, licensed or not. Each module keeps its own version table (`goose_db_version_ee_<module>`) and its tables start with `ee_`. The core migrations and the rows of every core table stay as they were. Until the license arrives the edition is `enterprise` with the license status `none`, and sign-in and sessions work as in Community.

### Identity providers: owners only

Only owners change identity providers, with a fresh second factor; admins read them. This holds in both editions for the core OIDC providers (`IdentityProviderService` refuses an admin with `permission_denied`; [Identity providers: owners only](/upgrading/#identity-providers-owners-only)), and in Enterprise also for SAML and LDAP providers, the SCIM token and Shared Signals streams. A script that changes them with an admin's session or token must use an owner's.

## Enterprise to Community

Run `werbot-server` of the core version the running Enterprise release is built on, or a newer patch of the same minor, in place of `werbot-server-ee`; never an older core ([Downgrade](/upgrading/#downgrade)). The steps are those above, the other way, with the gateways back on `werbot-server gateway`. Community takes the database as it is, without a migration error. It reads and writes no `ee_` table and keeps their rows, so a later move back to Enterprise finds every rule, setting and record there: the SAML provider is back, moderation and PII masking work again, and SIEM sinks deliver the events of the Community period without a gap.

What changes while Community runs:

- **Sign-in.** SAML and LDAP providers are not core providers: their sign-in stops. Core OIDC sign-in works. Members disabled through SCIM or Shared Signals stay disabled until an owner or admin reactivates them on the Members page.
- **Approval chains.** A request under an approval policy whose rule came from a module is refused with `approval rule unavailable` until an owner removes the rule from the policy (fail-closed). `chat_approve` stays set, but no chat channel runs, so approvers decide on **Requests**.
- **Auto-approval.** A condition that reads `risk` is false: such requests wait for a manual approval. Requests keep the ticket and risk they were created with.
- **ITSM tickets.** Warning: the ticket rules of policies are Enterprise data, so a policy with **Require a ticket** creates requests without a ticket check, and live grants are no longer checked against their tickets. Review those policies before the move.
- **Moderation and PII masking.** Warning: their rules stop applying. Sessions on moderated resources run without moderators, and session output is not masked.
- **Secret stores.** Stores of the Enterprise kinds stay listed and can be deleted. A session whose credential refers to one fails: it ends with `error`, and the audit event `secret.fetch` of the resource has `credential store unavailable`.
- **Dynamic database users and password rotation.** Sessions use the resource's own credential, and rotation stops. The admin credential of a resource is kept. Users left from sessions before the move keep their `wb-` names; drop them by hand ([Dynamic database users](/enterprise/dynamic-db-users/)).
- **Key stores.** Rotate CA keys and the OAuth signing key back to built-in keys before the move: Community has no key store kind, so every signature of a key in a store is refused with `key store unavailable`.
- **SIEM sinks.** A sink of a module kind stays listed and fails with `unknown sink kind`; it keeps its cursor, so no event is lost. Delete it if you stay on Community.
- **WORM.** S3 retentions and legal holds stay on the objects. Retention in Community does not see the rules and holds in the database, but an active hold still refuses the deletion of its organization ([Back to Community](/enterprise/worm/#back-to-community)).
- **Access reviews.** Rights that a review revoked stay revoked.

## License changes

A new license takes effect on every replica and gateway within seconds, without a restart. The states and what each allows: [License](/enterprise/license/#states).

| Change | Effect |
| --- | --- |
| `valid` to `warning` or `grace` | Nothing changes for modules or settings. The instance admins get an email (without one, the owners of every organization), and owners and admins see a banner. |
| `grace` to `expired` | Modules keep enforcing what is configured; module settings are frozen ([Frozen settings](/enterprise/license/#frozen-settings)). A change answers `license expired`. |
| Any state to `none` (deleted, or a token that no longer verifies) | Every module stops: its rules no longer apply, its calls answer `feature not licensed`, and its background work stops. |
| Upload of a renewed license | Settings can change again, and stopped modules start within seconds. |

Each state change writes the audit event `license.state` in every organization; the instance admins get an email on `warning`, `grace` and `expired`.

## Upgrade order

1. Read the core release notes and make a [backup](/upgrading/#backup).
2. Stop every server replica and `werbot-server-ee web`. Replicas of different versions do not run together.
3. Start the new `werbot-server-ee server`. One replica applies the core and module migrations under an advisory lock; the others wait.
4. Start `werbot-server-ee web` of the same version.
5. Upgrade the gateways one instance at a time, each online under Gateways before the next one. The server accepts gateways of the two previous minor releases until then ([Gateway versions](/gateway/#versions)).

With Docker Compose this is the core procedure with both files ([Upgrade a cluster](/upgrading/#upgrade-a-cluster)): set the new `WERBOT_VERSION` in `.env`, then `docker compose -f docker-compose.yaml -f docker-compose.ee.yaml pull` and `up -d --wait`.

### 1.3.0 or older to 1.3.1: the new program name

Up to and including 1.3.0 the archives and the program were called `werbot-ee`. From 1.3.1 on both are called `werbot-server-ee`; the old name is gone. When you move from 1.3.0 or older to 1.3.1 or newer, change these together with the version:

- **Commands and unit files.** A systemd unit, script, compose file or Kubernetes manifest that calls `werbot-ee` or `/werbot-ee` must call `werbot-server-ee` or `/werbot-server-ee`. The subcommands and flags stay the same.
- **Scripts with archive names.** `werbot-ee_<version>_linux_<arch>.tar.gz` is now `werbot-server-ee_<version>_linux_<arch>.tar.gz`, and `werbot-ee-pkcs11_<version>_linux_<arch>.tar.gz` is now `werbot-server-ee-pkcs11_<version>_linux_<arch>.tar.gz`. The archives of older releases keep their names.
- **The healthcheck in your compose file.** In `docker-compose.ee.yaml` change `/werbot-ee` to `/werbot-server-ee` ([Docker Compose](/enterprise/install/#docker-compose)). With the old line the container turns unhealthy and `up -d --wait` fails.

The image name does not change: `ghcr.io/werbot/werbot-ee`.

## Downgrade

Moving to an older `werbot-server-ee` is not supported: restore the backup made before the upgrade ([Downgrade](/upgrading/#downgrade)). For 1.3.0 or older also put back the old program name `werbot-ee`, in the healthcheck too.
