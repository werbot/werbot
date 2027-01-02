---
title: Install
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise is `werbot-server-ee`, the Enterprise build of `werbot-server`: the same server with the Enterprise modules and web UI compiled in, and the same roles (`server`, `gateway`, `web`, `migrate`, `healthcheck`, `version`) and settings ([Configuration](/configuration/)). Without a [license](/enterprise/license/) it works exactly like Community: the edition is `enterprise` and the license status `none`. The client stays `werbot` from the core releases; it is the same for both editions. Modules and editions: [Werbot Enterprise](/enterprise/).

## Images and archives

Releases are published in [werbot/werbot-ee-releases](https://github.com/werbot/werbot-ee-releases/releases); the images are in `ghcr.io/werbot/werbot-ee`. Both builds are for Linux, `amd64` and `arm64`.

| Image | Archive | Use |
| --- | --- | --- |
| `ghcr.io/werbot/werbot-ee:v<version>` | `werbot-server-ee_<version>_linux_<arch>.tar.gz` | Every setup without PKCS #11 key stores. A static binary; the image is distroless `static-debian13`. |
| `ghcr.io/werbot/werbot-ee:v<version>-pkcs11` | `werbot-server-ee-pkcs11_<version>_linux_<arch>.tar.gz` | [PKCS #11 key stores](/enterprise/kms/#pkcs-11): built with cgo, needs glibc; the image is distroless `base-debian13`. |

The archive name has the version without `v`, for example `werbot-server-ee_1.3.1_linux_amd64.tar.gz`; each archive holds `werbot-server-ee`, `LICENSE` and `README.md`. The image runs `werbot-server-ee server` as the non-root user `65532` with its state in `/var/lib/werbot`. Up to and including 1.3.0 the archives and the program were called `werbot-ee` ([The new program name](/enterprise/upgrading/#130-or-older-to-131-the-new-program-name)).

The `pkcs11` key store loads the vendor's PKCS #11 library into the server process. With the `-pkcs11` image, mount the library into the container under one of the directories the key store accepts (`/usr/lib`, `/usr/lib64`, `/usr/local/lib` or `/opt`): a regular `.so` or `.dylib` file reached without a symbolic link, not writable by group or others, and owned by root or by the user the server runs as (`65532` in the image). The full list of checks: [PKCS #11](/enterprise/kms/#pkcs-11).

Verify what you download before you run it: [Verifying releases](/enterprise/security/#verifying-releases).

## Docker Compose

Enterprise runs on the core quick start ([Install](/install/#docker-compose)) with one more compose file that swaps the image. Take `docker-compose.yaml` and `.env.example` from the core release the Enterprise release is built on (its release notes name that core version), and set `WERBOT_VERSION` to the Enterprise release:

```sh
export WERBOT_VERSION=v1.3.1   # the Enterprise release
export CORE_VERSION=v1.3.1     # the core release it is built on
mkdir werbot && cd werbot
curl -fsSLO https://raw.githubusercontent.com/werbot/werbot/$CORE_VERSION/deploy/docker-compose.yaml
curl -fsSL https://raw.githubusercontent.com/werbot/werbot/$CORE_VERSION/deploy/.env.example -o .env
sed -i.bak \
  -e "s|^WERBOT_VERSION=.*|WERBOT_VERSION=$WERBOT_VERSION|" \
  -e "s|^WERBOT_SECRET_KEY=.*|WERBOT_SECRET_KEY=$(openssl rand -base64 32)|" \
  -e "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=$(openssl rand -hex 24)|" \
  .env && rm .env.bak
```

Save this file as `docker-compose.ee.yaml` beside them:

```yaml
services:
  werbot:
    image: ghcr.io/werbot/werbot-ee:${WERBOT_VERSION:?set WERBOT_VERSION in .env, e.g. v1.3.1}
    healthcheck: { test: ["CMD", "/werbot-server-ee", "healthcheck"], interval: 10s, timeout: 5s, retries: 6, start_period: 30s }
```

For PKCS #11 key stores use the tag `${WERBOT_VERSION}-pkcs11` in it. Then start. `pull` also renews a PostgreSQL image that this host already has:

```sh
docker compose -f docker-compose.yaml -f docker-compose.ee.yaml pull
docker compose -f docker-compose.yaml -f docker-compose.ee.yaml up -d --wait
```

Pass both files to every later `docker compose` command. The rest of the quick start is the core one: the setup page on http://localhost:8080, the ports, [Remote access](/install/#remote-access) and the settings in `.env`. `GetFeatures` (and the web UI) reports the edition `enterprise` with the license status `none` until you upload a license.

## Binary

1. Download the archive for your architecture, `checksums.txt` and `checksums.txt.sigstore.json` from the release, and verify them ([Verifying releases](/enterprise/security/#verifying-releases)).
2. Unpack and install:

   ```sh
   tar -xzf werbot-server-ee_1.3.1_linux_amd64.tar.gz werbot-server-ee
   sudo install -m 0755 werbot-server-ee /usr/local/bin/werbot-server-ee
   ```

3. Run it in place of `werbot-server` with the same settings: `werbot-server-ee server`, `werbot-server-ee gateway`, `werbot-server-ee web`. The web UI with the Enterprise pages is served by `werbot-server-ee server` and by `werbot-server-ee web`, not by `werbot-server web`.

## License

Upload the license on **Instance, License** as an instance admin (the user who completed the setup, or the owners after an upgrade, [Instance admins](/organizations/#instance-admins)): [License](/enterprise/license/#upload). Every server replica and gateway picks it up within seconds, without a restart.

## Gateways

Run one edition per gateway pool. The modules `dyncreds` ([dynamic database users](/enterprise/dynamic-db-users/)), `moderation` ([moderated sessions](/enterprise/moderation/)), `pii` ([PII masking](/enterprise/pii/)), `rotation` ([password rotation](/enterprise/rotation/)) and `secrets` ([secret stores](/enterprise/secrets/)) work on the gateway, so a pool whose sessions use them needs `werbot-server-ee gateway` on every instance. The built-in gateway of `werbot-server-ee server --with-gateway` already is one.

When the online instances of a pool report different module sets, the pool is **degraded**: the Gateways page shows a badge and the API sets `Gateway.degraded`. A session that requires a module opens only on an instance that runs it; elsewhere the user gets `Gateway pool is missing a required module, contact your administrator` ([Mixed gateway pools](/enterprise/#mixed-gateway-pools)).

## Compatibility

- `werbot-server-ee vX.Y.Z` is built on the core release `vX.Y.*`: the release workflow refuses a core of another minor, an untagged core commit and a `replace` directive. Enterprise patch releases can come without a new core tag, so the patch numbers of the two may differ; the release notes of each Enterprise release name its core version.
- A server accepts gateways of its own minor release N and of the two before it, N-1 and N-2: `werbot-server-ee gateway` or `werbot-server gateway` ([Gateway versions](/gateway/#versions)). A gateway newer than the server is not supported ([Version skew](/api-stability/#version-skew)).
- The `werbot` client of any `1.x` release works with a newer server.
- The Enterprise API: [API stability](/enterprise/api-stability/). Upgrades and the move back to Community: [Upgrading](/enterprise/upgrading/).

## Key store request limits

Key stores sign with the provider's KMS or HSM, and the signatures of all organizations that share an account, project or vault count against the provider's request limits. Check them against your session start rate before you move CA keys into a store ([Key stores](/enterprise/kms/#the-keys-werbot-makes)).
