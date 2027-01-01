---
title: Security
sidebar:
  badge:
    text: Enterprise
---

How to check that an Enterprise release is genuine, what a release contains and what the license protects. The core security page covers the rest: reporting a vulnerability, supported versions and the threat model of the core ([Security](/security/)).

## Verifying releases

Every Enterprise release is signed keyless with cosign through GitHub OIDC, by the release workflow of the source repository `werbot/werbot-ee` (named `werbot/werbot-enterprise` up to v1.2.0, so the regexp below accepts both names). There is no signing key: nothing to leak, rotate or distribute. The signing identity is that workflow at the release tag, and each signature is recorded in the public Sigstore transparency log (Rekor) under that identity. The workflow builds the web UI in a separate job without `id-token`, so no bun or npm code runs in the job that signs.

From the release in [werbot/werbot-ee-releases](https://github.com/werbot/werbot-ee-releases/releases) download `checksums.txt`, `checksums.txt.sigstore.json` and the archive for your architecture, then:

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot-(enterprise|ee)/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt
cosign verify \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot-(enterprise|ee)/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/werbot/werbot-ee:v1.3.1
```

Check `ghcr.io/werbot/werbot-ee:v1.3.1-pkcs11` the same way. Expected output: `Verified OK`, `<archive>: OK` and `The cosign claims were validated`. Use cosign 3.x: the image signatures are stored in the new bundle format. To pin one release exactly, replace the regexp by the identity of that release, for v1.3.1 `--certificate-identity https://github.com/werbot/werbot-ee/.github/workflows/release.yml@refs/tags/v1.3.1`.

Up to and including 1.3.0 the archives and the program were called `werbot-ee`, and the files of those releases keep their names.

### With the release's trusted root

The archives can also be verified with the trusted root published in the same release instead of the one cosign downloads from the Sigstore TUF repository. Download `trusted_root.json` with the other files and add it to the first command:

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --trusted-root trusted_root.json \
  --certificate-identity-regexp '^https://github\.com/werbot/werbot-(enterprise|ee)/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt
```

This check uses three files of the release: `checksums.txt`, its bundle `checksums.txt.sigstore.json` and `trusted_root.json`, the trusted root of the public Sigstore instance taken from its TUF repository when the release was built. Verify each release with the file of that release: a later release carries a later root.

## SBOM

Each archive has an SPDX SBOM in the release assets, `*.tar.gz.sbom.json`. The image SBOM:

```sh
docker buildx imagetools inspect ghcr.io/werbot/werbot-ee:v1.3.1 --format '{{ json .SBOM }}'
```

## What a release contains

- The release builds only `werbot-server-ee` from `cmd/werbot-server-ee`: the archives and both images carry that one program.
- The release workflow builds from a tagged core release of the same minor version (`vX.Y`), never from an untagged core commit or a `replace` directive, and scans the code with `govulncheck` before it builds.
- No test code: the release binary links neither the module test harness nor any test package.
- No test key: the test license issuer exists only in test builds. The release binary does not carry it, and its server reads a license signed by that issuer as no license (`none`).

## License

### How a license is checked

- **Offline.** `werbot-server-ee` verifies the Ed25519 signature of the token with the issuer's public keys compiled into the release, chosen by the token's `kid`. It never calls the vendor, so no network path, outage or firewall rule affects the license. A token signed with a key the release does not know is refused with `license: unknown key`. The issuer's private key is never part of a release ([License format v1](/enterprise/api-stability/#license-format-v1)).
- **One installation.** The token names the installation ID (`aud`), and another installation refuses it with `license: wrong installation`. A restored backup or a copy of the database has the same ID and accepts the same license, so use a copy only to replace the installation ([License](/enterprise/license/#get-a-license)).
- **No revocation.** Nothing switches a license off remotely: it works until its states run out ([States](/enterprise/license/#states)). A renewed or changed license is a new token that replaces the old one.

### A changed or missing license

- **Any change to a token breaks it.** An edited token, on upload or in the database, fails the signature: upload refuses it with `license: bad signature` or `license: malformed`, and a stored token that no longer verifies puts the installation in the state `none`.
- **No license is Community.** In the state `none` every module stops: module rules such as moderation and PII masking no longer apply, while rules that fail closed keep refusing: a request under a module approval rule (`approval rule unavailable`) and a session whose credential refers to an Enterprise secret store kind (`credential store unavailable`) ([Enterprise to Community](/enterprise/upgrading/#enterprise-to-community)).
- **Who can change it.** Only [instance admins](/organizations/#instance-admins) read, upload or delete the license, with a fresh second factor when they have one or their organization requires one. Both changes are audited as events of the installation (`license.set`, `license.delete`): they are in no organization's audit log and no audit sink exports them; instance admins read them on **Instance, Audit log**. Every state change writes `license.state` in every organization.
- **Expiry never opens access.** After the grace period modules keep enforcing what is configured; only their settings are frozen ([Frozen settings](/enterprise/license/#frozen-settings)).
