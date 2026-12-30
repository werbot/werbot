# The package repositories at pkg.werbot.com

Runbook for the `deb` and `rpm` repositories that `install.sh` and the Linux tab of the gateway wizard use. CI builds the packages and the repositories and signs them. It does not create the key, the bucket, the DNS name or the secrets: you do, once, with the steps below. Nothing here runs by itself.

## Release condition

`pkg.werbot.com` is a condition of the release that ships the repository (1.3.0). Do not push that tag before:

- the signing key exists, its public part is in the repository and its fingerprint is published (steps 1 to 3),
- the GitHub environment, the bucket, the DNS name and the secrets exist (steps 4 to 6),
- the rehearsal of step 7 installed `werbot` from the rehearsal repository on a clean Debian and a clean Rocky.

Without them the command of the Linux tab does not work. Docker and Helm do not depend on this page. `release.yml` enforces what it can know: the job `pkg-key` stops a stable tag before anything is published while `deploy/pkg/werbot.asc` is empty, is not a public key or holds fewer than two valid signing subkeys (a pre-release tag only warns). It cannot read the secrets, so whether `PKG_GPG_KEY` belongs to that file is checked by the job `pkg-repo` (after the release) and, before the tag, by the rehearsal of step 7. A missing secret fails `pkg-repo`. The release itself is out by then, but the Linux command of its servers finds no package until you set the secrets and run the job again.

The repository holds stable versions only, so a release candidate server (`1.3.0-rc.N`) cannot test the one-command Linux install: its `install.sh` asks for the newest package, which is the previous stable one or none. Test the install after the stable tag, or on the candidate tree with `make packages pkg-check pkg-repo-local` and the rehearsal of step 7.

## What you need

- A machine that stays offline for step 1 and 2 (a laptop that you disconnect is enough) with GnuPG 2.2 or newer and a dedicated GnuPG directory, as the commands use, not your daily keyring.
- A machine with a checkout of `werbot/werbot`, `git`, `gh` (admin of the repository), `aws` (AWS CLI v2), `docker`, `curl` and GnuPG for the other steps; an account at an S3-compatible provider; control of the DNS zone `werbot.com`.

Each step ends with a check and the output to expect. `$FPR`, `$SUB1` and `$SUB2` are set in step 1 and saved in a file, so that later steps can set them again.

## What is published

| Path | Content |
| --- | --- |
| `gpg.key` | the whole public key, ASCII armor: the primary key and both signing subkeys |
| `apt/pool/main/werbot_<version>_<amd64\|arm64>.deb` | packages of every stable release |
| `apt/dists/stable/{InRelease,Release,Release.gpg}` | signed index; suite and codename `stable`, component `main` |
| `rpm/{x86_64,aarch64}/werbot-<version>-1.<arch>.rpm` | packages, each signed with `rpmsign` |
| `rpm/{x86_64,aarch64}/repodata/repomd.xml{,.asc}` | signed index (gzip metadata) |

The package is called `werbot` and holds `/usr/bin/werbot-server` (the gateway role), `/usr/bin/werbot` (`host enroll`), `/usr/lib/systemd/system/werbot-gateway.service` and the directory `/etc/werbot`. The unit runs `werbot-server gateway` as the user `werbot` and is not enabled by the package. The package version is the server version: `1.3.0`. A snapshot or release candidate has a `~` (`1.3.0~rc.1`), so it sorts before the release.

Clients:

```sh
# Debian, Ubuntu: apt reads an armored key file that ends in .asc through signed-by
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://pkg.werbot.com/gpg.key | sudo tee /etc/apt/keyrings/werbot.asc >/dev/null
echo 'deb [signed-by=/etc/apt/keyrings/werbot.asc] https://pkg.werbot.com/apt stable main' | sudo tee /etc/apt/sources.list.d/werbot.list
sudo apt-get update && sudo apt-get install werbot
```

```ini
# Rocky, RHEL, Fedora: /etc/yum.repos.d/werbot.repo, then: sudo dnf install werbot
[werbot]
name=Werbot
baseurl=https://pkg.werbot.com/rpm/$basearch
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=https://pkg.werbot.com/gpg.key
```

`install.sh` (the command of the Linux tab) does not download `gpg.key`: it carries `deploy/pkg/werbot.asc` of the release of the server that serves it and writes it to `/etc/apt/keyrings/werbot.asc` or `/etc/pki/rpm-gpg/RPM-GPG-KEY-werbot`. A repository with another key needs `--repo-key <file>`; a mirror of this one needs only `--repo`.

After `apt-get remove werbot` or `dnf remove werbot` these stay: the user and group `werbot`, `/etc/werbot` with `gateway.env` (it holds the join token), and `/var/lib/werbot` with the identity of the gateway and the recording spool. A new install on the same machine takes them over. To remove everything: `systemctl disable --now werbot-gateway` first, then the package, then `userdel werbot`, delete the directories `/etc/werbot` and `/var/lib/werbot` by hand, and delete the instance in the UI.

## 1. Create the signing key (offline machine)

The key is RSA 4096: a primary key that only certifies and stays offline, and two signing subkeys with different expiry. The release job signs with the first subkey. The second one is the reserve for the rotation: both are in `gpg.key` from the first day, so a rotation needs no action on any client (`pkg-repo-upkeep.md`). ed25519 is not used: RPM support for it on RHEL 8 and 9 is not proven.

```sh
export GNUPGHOME="$HOME/werbot-pkg-gnupg"
mkdir -m 700 "$GNUPGHOME"
gpg --quick-generate-key "Werbot Packages <support@werbot.com>" rsa4096 cert never    # asks twice for a passphrase for the primary key
FPR=$(gpg --list-keys --with-colons | awk -F: '/^fpr:/ { print $10; exit }')
gpg --quick-add-key "$FPR" rsa4096 sign 2y                                             # asks for the passphrase
gpg --quick-add-key "$FPR" rsa4096 sign 3y
SUB1=$(gpg --list-keys --with-colons "$FPR" | awk -F: '/^sub:/ { n++ } n == 1 && /^fpr:/ { print $10; exit }')
SUB2=$(gpg --list-keys --with-colons "$FPR" | awk -F: '/^sub:/ { n++ } n == 2 && /^fpr:/ { print $10; exit }')
printf 'FPR=%s\nSUB1=%s\nSUB2=%s\n' "$FPR" "$SUB1" "$SUB2" > werbot-pkg-key.env
gpg --armor --export "$FPR" > gpg.key
gpg --armor --export-secret-keys "$FPR" > werbot-pkg-primary.asc                       # asks for the passphrase
```

Use a mailbox you control in the user id. Choose a passphrase for the primary key and store it with `werbot-pkg-primary.asc` and the revocation certificate (`$GNUPGHOME/openpgp-revocs.d/<fingerprint>.rev`) in your password manager or on offline media. Without them you cannot rotate.

Check:

```sh
gpg --list-keys "$FPR"
```

Expect one `pub` line with `[C]` and two `sub` lines with `[S]`, the first expiring in two years and the second in three.

```sh
gpg --show-keys --with-colons gpg.key | grep -c '^sub:'
```

Expect `2`.

## 2. Make the CI copy of the first subkey (offline machine)

The release job cannot type a passphrase, so the secret holds the first subkey without one. The primary key and the second subkey never leave your machine. The block works in a throwaway GnuPG directory that it creates and removes itself:

```sh
rm -f werbot-ci-subkey.asc
gpg --armor --export-secret-subkeys "$SUB1!" > ci-source.asc          # asks for the passphrase
export GNUPGHOME="$(mktemp -d)"
gpg --import ci-source.asc
gpg --edit-key "$FPR" passwd save
gpg --list-secret-keys
echo test | gpg --batch --pinentry-mode error --local-user "$SUB1!" --clearsign > /dev/null &&
  gpg --armor --export-secret-subkeys "$SUB1!" > werbot-ci-subkey.asc
rm -rf "$GNUPGHOME" ci-source.asc
export GNUPGHOME="$HOME/werbot-pkg-gnupg"
```

Expect, in this order: `--edit-key` prints `error changing passphrase: No secret key` (it tries the primary key, which is not here: expected), asks for the old passphrase of the subkey (the one of step 1) and a new one (leave it empty and confirm), and may end with `Key not changed so no update needed` (status 2: the next lines decide). `gpg --list-secret-keys` shows `sec#` (the `#` marks the missing primary secret key) and exactly one `ssb` line. The file `werbot-ci-subkey.asc` is written only when the test signature needed no passphrase. Check: `head -1 werbot-ci-subkey.asc` prints `-----BEGIN PGP PRIVATE KEY BLOCK-----`. If the file is missing (gpg printed `No pinentry`), the passphrase is still there: run the block again.

Copy `gpg.key`, `werbot-pkg-key.env` and `werbot-ci-subkey.asc` to the machine of steps 3 to 8 (a USB stick; `werbot-ci-subkey.asc` is a secret, do not mail it). Move `werbot-pkg-primary.asc` and the directory `$HOME/werbot-pkg-gnupg` (it holds the primary key) to offline media, with the passphrase and the revocation certificate of step 1, and delete both from this machine. Only then can the machine go online.

## 3. Put the public key in the repository

The file `deploy/pkg/werbot.asc` holds the public key. `install.sh` embeds it, and the release job publishes it as `gpg.key`. Without a valid key in it, a stable tag stops at its start (`pkg-key`) and the `install.sh` of every server refuses to install. In the checkout (a pull request, as any change):

```sh
cp /path/to/gpg.key deploy/pkg/werbot.asc
. /path/to/werbot-pkg-key.env
gpg --show-keys --with-colons deploy/pkg/werbot.asc | awk -F: '/^fpr:/ { print $10 }'
```

Expect three lines: `$FPR`, `$SUB1` and `$SUB2`, in this order. The same check, as the release runs it: `sh deploy/pkg-repo.sh --check-key deploy/pkg/werbot.asc "$SUB1"` exits 0 and prints nothing (gpg may say once that it created `~/.gnupg`). Commit the file and merge it. In the same pull request put all three fingerprints, in this order and with these names, into the section "Package signing" of `docs/security.md` (the lines of the three roles) and on the website: `$FPR` is the primary key (certifies, kept offline), `$SUB1` the first signing subkey (signs the releases), `$SUB2` the second signing subkey (the reserve). `gpg --show-keys --fingerprint --with-subkey-fingerprint deploy/pkg/werbot.asc` prints them in the same order. A user compares them with `gpg.key` before the first install, and `dnf` shows the fingerprint of the signing subkey, not the primary one.

## 4. GitHub environment `release`

GitHub creates a missing environment without any protection the first time a job names it. Create it yourself, before the first tag.

1. Repository **Settings**, **Environments**, **New environment**, name `release`.
2. **Required reviewers**: add yourself (and a second maintainer), save.
3. **Deployment branches and tags**: **Selected branches and tags**, **Add deployment branch or tag rule**, type **Tag**, pattern `v*`.

Check:

```sh
gh api repos/werbot/werbot/environments/release --jq '[.protection_rules[].type]'
gh api repos/werbot/werbot/environments/release/deployment-branch-policies --jq '.branch_policies[] | [.name, .type]'
```

Expect `["required_reviewers"]` (other rules may be listed too) and `["v*","tag"]`.

## 5. Bucket, DNS name, access keys

1. Create an S3-compatible bucket that anyone can read, without a public listing.
2. Create two access keys: an admin key (read, write, delete; for the rehearsal and for pruning, keep it with you) and a CI key that can list, read and write this bucket and has no delete right.
3. Point `pkg.werbot.com` at the bucket, or at a CDN in front of it, with TLS. If a CDN caches, give `apt/dists/*` and `rpm/*/repodata/repomd.xml*` a cache time of a few minutes: clients read them first, and a long cache time hides a new release. The upload sets `Cache-Control: no-cache` on them already.
4. On Cloudflare, add a cache rule for this name (**Caching**, **Cache Rules**): hostname equals `pkg.werbot.com`, **Bypass cache**. Without it Cloudflare caches the `.gz` indexes and replaces their `no-cache` with the Browser Cache TTL of the zone, so a proxy or mirror can keep an old `Packages.gz` beside a new `InRelease`, and `apt` refuses the repository. Check it after the upload of step 7: `curl -sSI https://pkg.werbot.com/rehearsal/apt/dists/stable/main/binary-amd64/Packages.gz` shows `cache-control: no-cache`.

Set the variables for the rest of the page (the admin key now; the CI key goes into GitHub in step 6):

```sh
export PKG_S3_ENDPOINT=https://<endpoint of your provider>
export PKG_S3_BUCKET=<bucket name>
export AWS_ACCESS_KEY_ID=<admin key id>
export AWS_SECRET_ACCESS_KEY=<admin secret>
export AWS_DEFAULT_REGION=us-east-1                      # S3-compatible stores ignore the value, the CLI wants one
export AWS_REQUEST_CHECKSUM_CALCULATION=when_required    # newer CLI versions break some S3-compatible stores otherwise
export AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
```

Check that the bucket is writable and that the name serves it (a bucket without listing does not answer a request for `/`, so check an object):

```sh
echo ok > check.txt
aws --endpoint-url "$PKG_S3_ENDPOINT" s3 cp check.txt "s3://$PKG_S3_BUCKET/check.txt"
curl -fsS https://pkg.werbot.com/check.txt
aws --endpoint-url "$PKG_S3_ENDPOINT" s3 rm "s3://$PKG_S3_BUCKET/check.txt"
```

Expect `ok` from `curl`. If `curl` fails, the DNS name or the public read is not right yet.

## 6. Secrets

Store five secrets in the environment `release`. The CI key id and secret are the CI key of step 5, not the admin key.

```sh
gh secret set PKG_GPG_KEY --env release --repo werbot/werbot < werbot-ci-subkey.asc
printf '%s' "$PKG_S3_ENDPOINT" | gh secret set PKG_S3_ENDPOINT --env release --repo werbot/werbot
printf '%s' "$PKG_S3_BUCKET" | gh secret set PKG_S3_BUCKET --env release --repo werbot/werbot
printf '%s' '<CI key id>' | gh secret set PKG_S3_ACCESS_KEY_ID --env release --repo werbot/werbot
printf '%s' '<CI key secret>' | gh secret set PKG_S3_SECRET_ACCESS_KEY --env release --repo werbot/werbot
gh secret list --env release --repo werbot/werbot
```

Expect the five names `PKG_GPG_KEY`, `PKG_S3_ENDPOINT`, `PKG_S3_BUCKET`, `PKG_S3_ACCESS_KEY_ID` and `PKG_S3_SECRET_ACCESS_KEY`. Take `werbot-ci-subkey.asc` off this machine after step 7.

## 7. Rehearse before the tag

The repository gets its first packages from a stable release, so rehearse with a snapshot build and a prefix that no client uses. Work in the checkout, with the variables of step 5 (admin key) set. Define two helpers, `pkgrepo` and `fetchsums`; `pkg-repo-upkeep.md` uses them too. They need `GNUPGHOME` with the secret of the signing subkey in it.

```sh
. /path/to/werbot-pkg-key.env
ROOT=$PWD
# pkgrepo <packages-dir> <repo-dir> <checksums-dir>: deploy/pkg-repo.sh in the tool image, signing with $SUB1 from $GNUPGHOME
pkgrepo() {
  docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GNUPGHOME=/gnupg -e PKG_RESIGN \
    -v "$GNUPGHOME:/gnupg" -v "$ROOT/deploy/pkg-repo.sh:/pkg-repo.sh:ro" -v "$ROOT/deploy/pkg/werbot.asc:/gpg.key:ro" \
    -v "$(cd "$1" && pwd):/pkgs" -v "$(cd "$2" && pwd):/repo" -v "$(cd "$3" && pwd):/sums:ro" werbot-pkg-tools \
    sh /pkg-repo.sh /pkgs /repo "$SUB1" /gpg.key /sums
}
# fetchsums <repo-dir> <checksums-dir>: the checksums.txt of the GitHub release of every version in the repository (as the release job does; GNU find is in the tool image)
fetchsums() {
  mkdir -p "$2" && docker run --rm -v "$(cd "$1" && pwd):/repo:ro" -v "$ROOT/deploy/pkg-repo.sh:/pkg-repo.sh:ro" werbot-pkg-tools \
    sh /pkg-repo.sh --versions /repo > "$2/versions" || return 1
  while read -r v; do gh release download "v$v" -R werbot/werbot -p checksums.txt -O "$2/$v.txt" --clobber || return 1; done < "$2/versions"
}
make packages pkg-check pkg-repo-local       # Docker, bun and Go are enough
export GNUPGHOME="$(mktemp -d)"
gpg --import /path/to/werbot-ci-subkey.asc
mkdir -p dist/rehearsal dist/sums
pkgrepo dist dist/rehearsal dist/sums
rm -rf "$GNUPGHOME"; unset GNUPGHOME
```

`make ...` ends with `pkg-repo-local: ok (repository in .../dist/repo, key <fingerprint>)`. `pkgrepo` prints nothing; check `ls dist/rehearsal`: expect `apt  gpg.key  rpm`.

Upload it under the prefix `rehearsal/`, with the script the release job uses, and check the name:

```sh
sh deploy/pkg-publish.sh dist/rehearsal "s3://$PKG_S3_BUCKET/rehearsal"
curl -fsS https://pkg.werbot.com/rehearsal/apt/dists/stable/InRelease | head -3
```

Expect `-----BEGIN PGP SIGNED MESSAGE-----`, `Hash: SHA512` and an empty line. Then install from it. On a clean Debian 13 (for example `docker run --rm -it debian:13 sh`; install `curl` and `ca-certificates` first), set up the client of "What is published" with `https://pkg.werbot.com/rehearsal` in place of `https://pkg.werbot.com` in every URL, and run `apt-get update && apt-get install werbot`. Do the same on Rocky 9 (`docker run --rm -it rockylinux:9 sh`) with `dnf install werbot`. Then `werbot-server version` prints `werbot <snapshot version> (commit ...)`, for example `werbot 1.2.1-next (commit ...)` (the package version has `~` in place of `-`). `apt` accepts the key silently. `dnf` asks to import the key and shows the fingerprint of the signing subkey `$SUB1` (the line "First signing subkey" of `docs/security.md`), user id `Werbot Packages <support@werbot.com>`.

Last, prove that the committed key file and the signing key belong together: on a server built from the commit of step 3 (it carries `werbot.asc`), run its `install.sh` on a clean Debian with `--repo https://pkg.werbot.com/rehearsal`, with a join token and without `--repo-key`. It must end with `Gateway connected`.

When this works, remove the prefix (the admin key has the delete right; the prefix limits it to the rehearsal), and put `werbot-ci-subkey.asc` back on the offline media; `pkg-repo-upkeep.md` needs the secret of the signing subkey again:

```sh
aws --endpoint-url "$PKG_S3_ENDPOINT" s3 rm "s3://$PKG_S3_BUCKET/rehearsal/" --recursive
```

## 8. After the first stable release

1. Look at the run of `pkg-repo` (Actions, workflow `release`). It waits for the approval of a required reviewer.
2. Repeat the install of step 7 from `https://pkg.werbot.com` on a clean Debian and a clean Rocky.
3. Make the GHCR package `charts/werbot-gateway` public and run the `cosign verify` command of the chart from `docs/security.md`.

## What the release job does

`pkg-key` (first, before `release`): `sh deploy/pkg-repo.sh --check-key deploy/pkg/werbot.asc`; it fails a stable tag and warns for a pre-release. `pkg-repo` runs after `release` and `smoke`, for tags without a suffix, in the environment `release`, one run at a time (`concurrency: pkg-repo`, no cancel). `smoke` has verified the signed `checksums.txt`. The steps:

1. Download the four packages of the tag and check them against `checksums.txt`.
2. `aws s3 sync` the repository as it stands into a local directory (an empty bucket is a normal first run), then download the `checksums.txt` of the GitHub release of every version of any deb or rpm in it (the job's own read token; `pkg-repo.sh --versions` lists them).
3. Import the first subkey into a temporary GnuPG directory and run `deploy/pkg-repo.sh <packages> <repo> <subkey> deploy/pkg/werbot.asc <checksums>`. Trust starts at the GitHub releases, not at the bucket, and the whole bucket is hostile input: only packages named like a release may be in the pools (anything else, a symbolic link too, stops the run), every deb must match the checksums of its release, and every rpm must be listed there and verify with `rpm -K` against `werbot.asc`. A changed deb, a deb or rpm of no release, an unsigned rpm or one signed by another key stops the run with a text and changes nothing. The metadata is built from nothing in the bucket (`apt/dists` and the `repodata` directories are removed first). Then it adds the new packages, signs the new rpm files, rebuilds the metadata and signs `InRelease`, `Release.gpg` and `repomd.xml.asc`. A published package never changes: the same name with other content stops the run, a wrong package needs a new version. Nothing is removed: an older release stays installable (N-2 gateways install from here).
4. `deploy/pkg-publish.sh`: the packages first (the published metadata does not name them yet), then per side the indexes and at once the files that sign them. Nothing is deleted, and the CI key has no right to.

Failures:

- The job fails before the upload of the metadata: the bucket has new packages and the old metadata, which is consistent. Run the job again.
- The job fails during the upload: clients refuse the repository (they fail closed) until the signed files are there. Run the job again at once; it rebuilds everything from the bucket and the release.
- Two releases follow each other: the second run waits. GitHub keeps one waiting run per group and a newer run replaces it, so a middle release can be dropped. Run its job again: the repository only grows. After a change of the key file rerun only the newest tag: a rerun of an older tag publishes the `werbot.asc` of that tag as `gpg.key`.
- The step 3 text says a deb or an rpm of the bucket is wrong: somebody changed the bucket, or a key was replaced. Do not run again; find out first (compare with the GitHub release, `pkg-repo-upkeep.md` for a revoked key).
- A secret is missing: `pkg-repo` fails before it changes anything. The release and its images are out already. Set the secret (step 6) and run the job again.

The bucket grows by about four packages per release and the job downloads all of it. Keep the packages of at least the last three minor releases (`pkg-repo-upkeep.md`, "Pruning").

## Checks

`make packages pkg-check pkg-repo-local` builds `dist/*.deb` and `dist/*.rpm` (goreleaser snapshot) and checks, in throwaway containers, the package scripts, the order of the upload, the content of the packages, and a repository built with a throwaway key like the release key, the way `gpg`, `rpm` and `apt-get` do: tampered or wrongly signed files and a bucket that was changed are refused, a rerun leaves published files as they are, a series of releases with a change of the signing subkey and a revoked key stay installable. `release-snapshot` in `ci.yml` runs all three, and `pkg-repo-local` a second time with `PKG_BASE=ubuntu:24.04`: the tools of the runner that builds the published repository.
