# Keeping the package repositories: rotation, a leaked key, pruning

Runbook for the work after `pkg-repo.md` is done. The commands use the helpers `pkgrepo` and `fetchsums` of its step 7 (define them again in a new shell), the variables of `werbot-pkg-key.env` and, where it says so, the secret of the signing subkey in a throwaway `GNUPGHOME` that the block creates and removes itself. In `werbot-pkg-key.env`, `SUB1` is the subkey that signs now: `pkgrepo` reads it, and a revoked one stops the script.

## Bring the primary key back (rotation and leaked key)

Both need the primary key. Take the offline media to the offline machine and put the directory `werbot-pkg-gnupg` back as `$HOME/werbot-pkg-gnupg`, with `werbot-pkg-key.env`:

```sh
export GNUPGHOME="$HOME/werbot-pkg-gnupg"
. ./werbot-pkg-key.env
gpg --list-secret-keys "$FPR"
```

Expect `sec` (not `sec#`) and the subkeys. When the work is done, export the key again, because the old `werbot-pkg-primary.asc` lacks the new reserve subkey, and put both on the offline media and delete them from the machine:

```sh
gpg --armor --export-secret-keys "$FPR" > werbot-pkg-primary.asc      # asks for the passphrase
```

## Rotation

The first subkey expires after two years: `apt` refuses a Release file signed with an expired key. A client keeps the `gpg.key` that it fetched at its first install, and a server the `werbot.asc` of its own release. Both subkeys were in that file from the start, so switching the job to the second subkey needs no client action. Switch in good time.

1. Bring the primary key back (above). In `werbot-pkg-key.env` set `SUB1` to the value of `SUB2`, and read the file again.
2. Step 2 of `pkg-repo.md` again, which now exports the new `$SUB1`. Set `PKG_GPG_KEY` from the new `werbot-ci-subkey.asc` (its step 6) and push the next stable tag. Check with `gpg --verify InRelease` on a downloaded copy: `using RSA key` shows the new `$SUB1`.
3. Add the next reserve subkey: `gpg --quick-add-key "$FPR" rsa4096 sign 3y`. Write its fingerprint to `werbot-pkg-key.env` (`SUB3=`). Export `gpg --armor --export "$FPR" > gpg.key` and replace `deploy/pkg/werbot.asc` in a pull request. Export the primary key again (above). Update the three fingerprints in `docs/security.md` and on the website (the roles are the same: primary, first signing subkey, second signing subkey).

The new subkey must be in `werbot.asc` two minor releases before it signs: a server keeps serving the key of its own release, and a client with an older file refuses the repository. Such a client has one way out, by hand:

```sh
# apt: fetch the key again
curl -fsSL https://pkg.werbot.com/gpg.key | sudo tee /etc/apt/keyrings/werbot.asc >/dev/null && sudo apt-get update
# dnf: remove the old key first, `rpm --import` of the new file changes nothing while the old one is there
sudo rpm -e $(rpm -q gpg-pubkey --qf '%{NAME}-%{VERSION}-%{RELEASE} %{SUMMARY}\n' | grep -i werbot | cut -d' ' -f1)
sudo rpm --import https://pkg.werbot.com/gpg.key
```

## A leaked or lost `PKG_GPG_KEY`: a revoked subkey

Revoking a subkey has a cost: rpm refuses every file that it signed, and `pkg-repo.sh` refuses a repository with such files. They must be signed again, with the same content. This is the one exception to "a published file never changes": `PKG_RESIGN=1` (only the value 1) replaces a published rpm by the rpm of its GitHub release (the script checks that header and payload digests are the same), signed with the new subkey. Debs are not touched. A file with a revoked subkey in it is refused by `pkg-repo.sh --check-key`, because rpm of RHEL 9 cannot import it: the key file that you publish holds the valid subkeys only. A client that has the old key file keeps trusting the leaked subkey until it fetches `gpg.key` again (the commands at the end of "Rotation"); tell the users.

1. Delete the secret at once: `gh secret delete PKG_GPG_KEY --env release --repo werbot/werbot`. No release publishes meanwhile.
2. Bring the primary key back (above). Add the new reserve subkey first, then revoke the first one, then export the valid subkeys only:

```sh
gpg --quick-add-key "$FPR" rsa4096 sign 3y
gpg --edit-key "$FPR"            # type: key 1, revkey, y, 1, an empty description line, y, save
SUB3=$(gpg --list-keys --with-colons "$FPR" | awk -F: '/^sub:/ { n++ } n == 3 && /^fpr:/ { print $10; exit }')
gpg --armor --export "$SUB2!" "$SUB3!" > gpg.key
printf 'FPR=%s\nSUB1=%s\nSUB3=%s\n' "$FPR" "$SUB2" "$SUB3" > werbot-pkg-key.env
. ./werbot-pkg-key.env
sh /path/to/checkout/deploy/pkg-repo.sh --check-key gpg.key "$SUB2" && gpg --show-keys --with-colons gpg.key | awk -F: '/^sub:/ { print $2 }'
```

   Expect the key check to print nothing and the awk line `u` twice (no `r`). The env file now names the second subkey as the signing one.
3. Step 2 of `pkg-repo.md` again, for the new `$SUB1` (it needs the primary key directory). Then export the primary key again (above) and move it to the offline media. Update the fingerprints in `docs/security.md` and on the website: the first signing subkey is the old second one, the second is the new reserve; the revoked one goes. Replace `deploy/pkg/werbot.asc` with `gpg.key` in a pull request and merge it; set `PKG_GPG_KEY` from the new `werbot-ci-subkey.asc` (its step 6).
4. Sign the old rpm files again, in the checkout, with the helpers defined (`ROOT` is the checkout). The checkout must hold the merged `werbot.asc`: the block starts with `git pull` and checks that file against the new `gpg.key` (the copy of it on this machine): the two checks print nothing when it is right; stop if one prints. It makes its own `GNUPGHOME`, imports the new CI subkey and removes only that directory:

```sh
git pull
. /path/to/werbot-pkg-key.env
sh deploy/pkg-repo.sh --check-key deploy/pkg/werbot.asc "$SUB1"
cmp deploy/pkg/werbot.asc /path/to/gpg.key
mkdir resign && cd resign
export GNUPGHOME="$(mktemp -d)"
gpg --import /path/to/werbot-ci-subkey.asc
export PKG_RESIGN=1
aws --endpoint-url "$PKG_S3_ENDPOINT" s3 sync "s3://$PKG_S3_BUCKET" repo --exclude 'rehearsal/*'
fetchsums repo sums
mkdir -p orig
while read -r v; do gh release download "v$v" -R werbot/werbot -p '*.rpm' -D orig --clobber; done < sums/versions
pkgrepo orig repo sums && sh "$ROOT/deploy/pkg-publish.sh" repo "s3://$PKG_S3_BUCKET"
unset PKG_RESIGN
rm -rf "$GNUPGHOME"; unset GNUPGHOME
cd ..
```

   Expect only the warning that the first subkey was revoked (and `Could not set GPG_TTY`), no error. Check: `rpm -K` of a published rpm (in the tool image, with the new `gpg.key` imported) says `signatures OK`. If it stops with "is not signed by the key", an original of some release is missing in `orig`. The same run signs `InRelease` and `repomd.xml.asc` anew, so the metadata no longer comes from the revoked subkey. The same block re-signs the rpm files before their subkey expires (with the key file of that day).
5. The signed files change under the same names: purge `rpm/*` and `apt/dists/*` in the CDN, if there is one.

## Pruning

Do this only when you must (a wrong package that cannot stay, or disk). The job and the CI key never delete. Use the admin key of step 5 of `pkg-repo.md` and delete named files only, never a whole prefix with `--delete`. The block makes its own `GNUPGHOME` for the metadata and removes only that:

```sh
mkdir prune && cd prune
export GNUPGHOME="$(mktemp -d)"
gpg --import /path/to/werbot-ci-subkey.asc
. /path/to/werbot-pkg-key.env
aws --endpoint-url "$PKG_S3_ENDPOINT" s3 sync "s3://$PKG_S3_BUCKET" repo --exclude 'rehearsal/*'
ls repo/apt/pool/main repo/rpm/*/*.rpm        # the listing must show every release that you keep
rm repo/apt/pool/main/werbot_1.2.0_*.deb repo/rpm/*/werbot-1.2.0-*.rpm
mkdir none
fetchsums repo sums
pkgrepo none repo sums && sh "$ROOT/deploy/pkg-publish.sh" repo "s3://$PKG_S3_BUCKET"
rm -rf "$GNUPGHOME"; unset GNUPGHOME
cd ..
```

The new metadata is published first (the upload removes nothing). Then delete the old files by name, one `aws s3 rm` for each key you removed (`apt/pool/main/werbot_1.2.0_amd64.deb`, `rpm/x86_64/werbot-1.2.0-1.x86_64.rpm`, and so on). Metadata first, files second: no index names a missing file at any time.
