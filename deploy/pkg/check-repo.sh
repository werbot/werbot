#!/bin/sh
# shellcheck disable=SC2034,SC2154
# Builds the package repository from the packages in <dist-dir> with throwaway keys and checks it the way a
# client does. Run by `make pkg-repo-local` in the tool image, as root, in a throwaway container.
#
#   check-repo.sh <dist-dir> <pkg-repo.sh>
#
# The release key is not involved: key "a" is made here like the release key (RSA 4096, a primary key that
# certifies, two signing subkeys), and pkg-repo.sh sees the secret of one subkey only, as in the release job.
# Key "b" plays the wrong key. check-lib.sh has the client (verify) and the helpers.
#
# 1. the real packages: build, rerun, layout, the refusals of pkg-repo.sh itself (a published file with
#    other content, a repository that the bucket may have changed, a wrong key), the refusals of a client.
#    The repository is copied to <dist-dir>/repo (with gpg.key) when everything has passed.
# 2. check-rotation.sh: a series of releases, a change of the signing subkey, a revoked key, the key file check.
#
# Every refusal follows the same check passing on the untouched repository, and the step that refused is
# named: a refusal for another reason fails the run.
set -eu

dist=${1:?usage: check-repo.sh <dist-dir> <pkg-repo.sh>}
mk=${2:?usage: check-repo.sh <dist-dir> <pkg-repo.sh>}

if [ "$(id -u)" -ne 0 ] || { [ ! -f /.dockerenv ] && [ ! -f /run/.containerenv ]; }; then
	echo "FAIL: run it as root inside a throwaway container (make pkg-repo-local)" >&2
	exit 1
fi

# the repositories are built and cloned in $w, one file system: the clones are hard links. $dist is a
# bind mount, and a repository from an earlier run must not be taken for this one.
rm -rf "$dist/repo"
w=$(mktemp -d)
repo=$w/repo
cleanup() {
	[ -z "${OWNER:-}" ] || chown -R "$OWNER" "$dist/repo" 2>/dev/null || true
	rm -rf "$w"
}
trap cleanup EXIT
# the variables w, mk, want_ver, want_deb, v and out are shared with check-lib.sh
# shellcheck source=/dev/null
. "$(dirname "$0")/check-lib.sh"

arch=$(dpkg --print-architecture)
rarch=$(rpm --eval %_arch)
set -- "$dist"/werbot_*_"$arch".deb
[ -f "$1" ] || fail "no deb for $arch in $dist"
ver=$(dpkg-deb -f "$1" Version)
mkdir "$w/pkgs" "$w/empty"
cp "$dist"/*.deb "$dist"/*.rpm "$w/pkgs/"
newkey a 4096
newkey b 2048

# ---- 1. the real packages: build, rebuild, verify
want_ver=$ver want_deb=$dist/werbot_${ver}_$arch.deb
release_sums "$ver" "$w/pkgs"
build "$repo" a 1 "$w/pkgs" || fail "pkg-repo.sh exited with $?"
accept "first build into an empty directory" "$repo" "$w/a.pub"
cmp "$repo/gpg.key" "$w/a.pub" || fail "gpg.key is not the public key as it was given"
# the names of the repodata files carry a checksum
tree() { (cd "$repo" && find . | sed -E 's#(/repodata/)[0-9a-f]{32,}-#\1HASH-#' | LC_ALL=C sort); }
tree >"$w/tree"
sums "$repo" >"$w/sums"
build "$repo" a 1 "$w/pkgs" || fail "second run: pkg-repo.sh exited with $?"
build "$repo" a 1 "$w/empty" || fail "run without packages: pkg-repo.sh exited with $?"
tree | cmp - "$w/tree" || fail "a second run changed the set of files"
sums "$repo" | cmp - "$w/sums" || fail "a second run changed a package: files that are published stay as they are"
accept "second run with the same packages, third without packages" "$repo" "$w/a.pub"

# clone <name>: a copy of the repository as it stands (hard links), in $w/<name>
clone() { cp -al "$repo" "$w/$1"; }

# pkg-repo.sh itself refuses, and leaves the repository alone (each call passed above with right inputs)
mkdir "$w/other-deb" "$w/other-rpm"
cp "$dist/werbot_${ver}_$arch.deb" "$w/other-deb/"
flip "$w/other-deb/werbot_${ver}_$arch.deb"
cp "$dist/werbot-$ver-1.$rarch.rpm" "$w/other-rpm/"
flip "$w/other-rpm/werbot-$ver-1.$rarch.rpm"
refuse_script "a published deb with other content" "other content" "$w/other-deb" a 1 "$(cat "$w/a.sub1")" "$w/a.pub"
refuse_script "a published rpm with other content" "other content" "$w/other-rpm" a 1 "$(cat "$w/a.sub1")" "$w/a.pub"
GNUPGHOME=$w/a-admin gpg --batch --armor --export "$(cat "$w/a.sub1")!" >"$w/a1.pub"
refuse_script "a public key with one signing subkey" "no second signing subkey" "$w/empty" a 1 "$(cat "$w/a.sub1")" "$w/a1.pub"
refuse_script "a subkey that is not in the public key" "is not a valid signing subkey" "$w/empty" b 1 "$(cat "$w/b.sub1")" "$w/a.pub"
refuse_script "a subkey whose secret is not in the keyring" "is not in the keyring" "$w/empty" a 1 "$(cat "$w/a.sub2")" "$w/a.pub"

# what the bucket holds is not trusted: each of these is a repository that somebody with write access changed
sub1=$(cat "$w/a.sub1")
clone n1
flip "$w/n1/apt/pool/main/werbot_${ver}_$arch.deb"
refuse_script "an older deb that changed in the repository" "differs from the file of release" "$w/empty" a 1 "$sub1" "$w/a.pub" "$w/n1"
clone n2
cp "$dist/werbot_${ver}_$arch.deb" "$w/n2/apt/pool/main/werbot_9.9.9_$arch.deb"
refuse_script "a deb that no release has" "no checksums of release 9.9.9" "$w/empty" a 1 "$sub1" "$w/a.pub" "$w/n2"
mkdir "$w/checks-nodeb"
grep -v '\.deb$' "$w/checks/$ver.txt" >"$w/checks-nodeb/$ver.txt"
refuse_script "a deb that its release does not list" "differs from the file of release" "$w/empty" a 1 "$sub1" "$w/a.pub" "$repo" "$w/checks-nodeb"
clone n4
rm -f "$w/n4/rpm/$rarch/werbot-$ver-1.$rarch.rpm"
cp "$dist/werbot-$ver-1.$rarch.rpm" "$w/n4/rpm/$rarch/"
refuse_script "an unsigned rpm in the repository" "is not signed by the key" "$w/empty" a 1 "$sub1" "$w/a.pub" "$w/n4"
# the same unsigned rpm is in <packages-dir>: it is still not accepted, and before anything is added
mkdir "$w/pk8"
cp "$dist/werbot-$ver-1.$rarch.rpm" "$w/pk8/"
cp "$dist/werbot_${ver}_$arch.deb" "$w/pk8/werbot_9.9.9_$arch.deb"
refuse_script "an unsigned rpm that the release has too" "is not signed by the key" "$w/pk8" a 1 "$sub1" "$w/a.pub" "$w/n4"
# a new rpm with a broken payload is not signed (rpmsign refuses it)
mkdir "$w/new-bad"
cp "$dist/werbot-$ver-1.$rarch.rpm" "$w/new-bad/werbot-9.9.9-1.$rarch.rpm"
flip "$w/new-bad/werbot-9.9.9-1.$rarch.rpm"
clone n7
if (GNUPGHOME=$w/a-ci1 sh "$mk" "$w/new-bad" "$w/n7" "$sub1" "$w/a.pub" "$w/checks") >"$w/b.out" 2>&1; then fail "a new rpm with a broken payload: pkg-repo.sh accepts it"; fi
grep -q "not signing corrupt package" "$w/b.out" || fail "a new rpm with a broken payload: no 'not signing corrupt package' in: $(tail -n 2 "$w/b.out")"
echo "ok   a new rpm with a broken payload (refused by rpmsign)"

# the whole tree is hostile input: every file that is not a package of the pools stops the run, whatever it is
nl=$(printf 'x\ny')
nh=0
mkdir "$w/pk9" # a new package is in <packages-dir> too: the run must stop before it is added
cp "$dist/werbot_${ver}_$arch.deb" "$w/pk9/werbot_9.9.9_$arch.deb"
hostile() { # <label> <path in the repository> [<link target instead of a file>]
	nh=$((nh + 1))
	clone "h$nh"
	mkdir -p "$(dirname "$w/h$nh/$2")"
	if [ -n "${3:-}" ]; then ln -s "$3" "$w/h$nh/$2"; else cp "$dist/werbot_${ver}_$arch.deb" "$w/h$nh/$2"; fi
	refuse_script "$1" "is not allowed in the repository" "$w/pk9" a 1 "$sub1" "$w/a.pub" "$w/h$nh"
}
hostile "a udeb in the pool" "apt/pool/main/werbot_${ver}_$arch.udeb"
hostile "a ddeb in the pool" "apt/pool/main/werbot_${ver}_$arch.ddeb"
hostile "a deb in a subdirectory of the pool" "apt/pool/main/sub/werbot_${ver}_$arch.deb"
hostile "a deb with a line break in its name" "apt/pool/main/werbot_${ver}_$arch$nl.deb"
hostile "a deb with a line break in its version" "apt/pool/main/werbot_${ver}${nl}_$arch.deb"
hostile "a symbolic link in the pool" "apt/pool/main/werbot_9.9.9_$arch.deb" "werbot_${ver}_$arch.deb"
hostile "a file that is no package in the rpm pool" "rpm/$rarch/notes.txt"
hostile "an rpm in a subdirectory of the rpm pool" "rpm/$rarch/sub/werbot-$ver-1.$rarch.rpm"
hostile "repodata below a subdirectory of the rpm pool" "rpm/$rarch/sub/repodata/x.modulemd-defaults.yaml"
# a package of <packages-dir> with another name stops the run before the metadata is built
mkdir "$w/pk-odd"
cp "$dist/werbot_${ver}_$arch.deb" "$w/pk-odd/werbot_${ver}_riscv.deb"
clone n9
if (GNUPGHOME=$w/a-ci1 sh "$mk" "$w/pk-odd" "$w/n9" "$sub1" "$w/a.pub" "$w/checks") >"$w/b.out" 2>&1; then fail "a package with another name in <packages-dir>: pkg-repo.sh accepts it"; fi
grep -q "is not allowed in the repository" "$w/b.out" || fail "a package with another name: no 'is not allowed' in: $(tail -n 2 "$w/b.out")"
[ "$(treesum "$w/n9/apt/dists")" = "$(treesum "$repo/apt/dists")" ] || fail "a package with another name: the metadata was built"
echo "ok   a package with another name in <packages-dir> (refused: is not allowed in the repository)"
# an rpm that our key signed but no release has (for example a rehearsal package), and one that its release does not list
clone n8
cp "$w/n8/rpm/$rarch/werbot-$ver-1.$rarch.rpm" "$w/n8/rpm/$rarch/werbot-9.9.9-1.$rarch.rpm"
refuse_script "an rpm of no release, signed by the key" "no checksums of release 9.9.9" "$w/empty" a 1 "$sub1" "$w/a.pub" "$w/n8"
mkdir "$w/checks-noname"
grep -v '\.rpm$' "$w/checks/$ver.txt" >"$w/checks-noname/$ver.txt"
refuse_script "an rpm that its release does not list" "is not in the checksums of release" "$w/empty" a 1 "$sub1" "$w/a.pub" "$repo" "$w/checks-noname"
# the metadata is built from nothing old: changed old indexes and files that nobody published do not reach the signed ones
clone p1
mv "$w/p1/rpm/$rarch/repodata" "$w/p1/repodata.old" && mkdir "$w/p1/rpm/$rarch/repodata"
for f in "$w/p1/repodata.old"/*; do cp "$f" "$w/p1/rpm/$rarch/repodata/${f##*/}"; done
rm -rf "$w/p1/repodata.old"
pg=$(ls "$w/p1/rpm/$rarch/repodata/"*primary.xml.gz)
gunzip -c "$pg" |
	sed -e 's#pkgid="YES">[0-9a-f]*<#pkgid="YES">aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa<#' \
		-e 's#</format>#<rpm:requires><rpm:entry name="evil-dep"/></rpm:requires></format>#' | gzip -n >"$pg.new"
mv "$pg.new" "$pg"
sed -i 's#</repomd>#<data type="group"><location href="repodata/group.xml"/><checksum type="sha256">aa</checksum></data></repomd>#' "$w/p1/rpm/$rarch/repodata/repomd.xml"
for e in "$w/p1/apt/dists/stable/main/binary-i386/Packages" "$w/p1/apt/dists/stable/Packages" "$w/p1/apt/dists/stable/main/binary-amd64/Packages.xz"; do
	mkdir -p "${e%/*}"
	echo junk >"$e"
done
build "$w/p1" a 1 "$w/empty" || fail "old metadata: pkg-repo.sh exited with $?"
[ "$(grep -o 'main/binary-[a-z0-9]*/Packages[.a-z]*' "$w/p1/apt/dists/stable/Release" | LC_ALL=C sort -u | tr '\n' ' ')" = "main/binary-amd64/Packages main/binary-amd64/Packages.gz main/binary-arm64/Packages main/binary-arm64/Packages.gz " ] ||
	fail "Release lists other indexes than the four built ones"
for a in x86_64 aarch64; do
	[ "$(grep -o '<data type="[a-z_]*"' "$w/p1/rpm/$a/repodata/repomd.xml" | LC_ALL=C sort | tr '\n' ' ')" = '<data type="filelists" <data type="other" <data type="primary" ' ] || fail "repomd.xml of $a lists other files than primary, filelists, other"
done
pg=$(ls "$w/p1/rpm/$rarch/repodata/"*primary.xml.gz)
! zcat "$pg" | grep -q evil-dep || fail "a requirement of the old primary.xml is in the new one"
zcat "$pg" | grep -q "pkgid=\"YES\">$(sha256sum <"$w/p1/rpm/$rarch/werbot-$ver-1.$rarch.rpm" | cut -d' ' -f1)<" || fail "the checksum in primary.xml is not the sha256 of the rpm"
accept "changed old metadata and extra files in the repository, built anew" "$w/p1" "$w/a.pub"
# gpg.key is whatever the bucket made of it: the key is written as a file
clone q5
rm -f "$w/q5/gpg.key"
mkdir "$w/q5/gpg.key"
echo x >"$w/q5/gpg.key/y"
build "$w/q5" a 1 "$w/empty" || fail "gpg.key as a directory: pkg-repo.sh exited with $?"
[ -f "$w/q5/gpg.key" ] || fail "gpg.key was a directory in the repository: it is still no file"
cmp "$w/q5/gpg.key" "$w/a.pub" || fail "gpg.key was a directory in the repository: it is not the public key now"
echo "ok   gpg.key was a directory in the repository (written as the public key)"

# ---- layout
rel=$repo/apt/dists/stable/Release
for line in 'Origin: Werbot' 'Label: Werbot' 'Suite: stable' 'Codename: stable' 'Architectures: amd64 arm64' 'Components: main'; do
	grep -qx "$line" "$rel" || fail "Release has no line '$line'"
done
for a in amd64 arm64; do
	grep -qx "Package: werbot" "$repo/apt/dists/stable/main/binary-$a/Packages" || fail "Packages of $a lists no werbot"
	grep -q "main/binary-$a/Packages.gz" "$rel" || fail "Release does not list Packages.gz of $a"
done
grep -qx "Filename: pool/main/werbot_${ver}_amd64.deb" "$repo/apt/dists/stable/main/binary-amd64/Packages" || fail "Packages of amd64 lists another file"
for a in x86_64 aarch64; do
	[ -s "$repo/rpm/$a/repodata/repomd.xml" ] || fail "no repomd.xml for $a"
	[ -f "$repo/rpm/$a/werbot-$ver-1.$a.rpm" ] || fail "rpm repository of $a lacks werbot-$ver-1.$a.rpm"
	ls "$repo/rpm/$a/repodata/"*primary.xml.gz >/dev/null || fail "the metadata of $a is not gzip"
done
echo "ok   layout: Release fields, Packages and repodata of both architectures"

# ---- refusals of a client; each is a clone of the repository that was just accepted
clone t1
for a in amd64 arm64; do
	flip "$w/t1/apt/dists/stable/main/binary-$a/Packages"
	flip "$w/t1/apt/dists/stable/main/binary-$a/Packages.gz"
done
refuse "Packages changed after signing" "$w/t1" "$w/a.pub" apt-update "Hash Sum mismatch"
clone t2
flip "$w/t2/apt/dists/stable/InRelease"
refuse "InRelease changed" "$w/t2" "$w/a.pub" inrelease
clone t3
flip "$w/t3/rpm/x86_64/repodata/repomd.xml"
refuse "repomd.xml changed after signing" "$w/t3" "$w/a.pub" repomd-x86_64
clone t4
flip "$w/t4/rpm/x86_64/werbot-$ver-1.x86_64.rpm"
refuse "rpm changed after signing" "$w/t4" "$w/a.pub" rpm-sig
clone t5
rm -f "$w/t5/rpm/x86_64/werbot-$ver-1.x86_64.rpm"
cp "$dist/werbot-$ver-1.x86_64.rpm" "$w/t5/rpm/x86_64/"
refuse "unsigned rpm in the repository" "$w/t5" "$w/a.pub" rpm-sig
clone t6
flip "$w/t6/apt/pool/main/werbot_${ver}_$arch.deb"
refuse "deb changed after signing" "$w/t6" "$w/a.pub" apt-download

build "$w/repo-b" b 1 "$w/pkgs" || fail "pkg-repo.sh with the other key exited with $?"
accept "repository signed by the other key, its own key" "$w/repo-b" "$w/b.pub"
refuse "repository signed by the other key, the release key" "$w/repo-b" "$w/a.pub" inrelease
clone t7
rm -f "$w/t7/rpm/x86_64/werbot-$ver-1.x86_64.rpm"
cp "$w/repo-b/rpm/x86_64/werbot-$ver-1.x86_64.rpm" "$w/t7/rpm/x86_64/"
refuse "rpm signed by the other key inside correct metadata" "$w/t7" "$w/a.pub" rpm-sig
clone n5
rm -f "$w/n5/rpm/$rarch/werbot-$ver-1.$rarch.rpm"
cp "$w/repo-b/rpm/$rarch/werbot-$ver-1.$rarch.rpm" "$w/n5/rpm/$rarch/"
refuse_script "an rpm signed by another key in the repository" "is not signed by the key" "$w/empty" a 1 "$sub1" "$w/a.pub" "$w/n5"
clone t8
rm -f "$w/t8/rpm/x86_64/repodata/repomd.xml.asc"
gpg --homedir "$w/b-ci1" --batch --local-user "$(cat "$w/b.sub1")!" --armor --detach-sign \
	--output "$w/t8/rpm/x86_64/repodata/repomd.xml.asc" "$w/t8/rpm/x86_64/repodata/repomd.xml"
refuse "repomd.xml signed by the other key" "$w/t8" "$w/a.pub" repomd-x86_64

sh "$(dirname "$0")/check-rotation.sh" "$mk"

cp -a "$repo" "$dist/repo"
echo "pkg-repo-local: ok (repository in $dist/repo, key $(cat "$w/a.fpr"))"
