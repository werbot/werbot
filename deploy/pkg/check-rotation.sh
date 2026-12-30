#!/bin/sh
# shellcheck disable=SC2034,SC2154
# Series of releases, change of the signing subkey, a revoked key and the check of the key file, with
# stand-in packages and throwaway keys. Run by check-repo.sh (`make pkg-repo-local`), in a throwaway container.
#
#   check-rotation.sh <pkg-repo.sh>
#
# 1. releases 1.2.0, 1.3.0 (first subkey), then the second subkey signs a patch 1.2.1 of the older minor; a client
#    that kept the first gpg.key accepts the result, and the published files stay as they are.
# 2. the first subkey leaks: a reserve subkey is added, the first one is revoked, the key file is replaced by
#    the valid subkeys only (rpm 4.16 cannot import a file with a revoked one). A client with the new key file
#    refuses the old rpm files; PKG_RESIGN=1 signs them again from their originals.
# 3. the check of the key file (pkg-repo.sh --check-key): what a stable tag needs.
# 4. the versions of a repository (pkg-repo.sh --versions) come from every package file.
set -eu

mk=${1:?usage: check-rotation.sh <pkg-repo.sh>}
# shellcheck source=/dev/null
. "$(dirname "$0")/check-lib.sh"
init
mkdir "$w/qdb" "$w/empty"

arch=$(dpkg --print-architecture)
rarch=$(rpm --eval %_arch)
newkey a 2048
newkey c 2048
for rv in 1.2.0 1.3.0 1.2.1; do
	mkdir "$w/r-$rv"
	standin_deb "$rv" "$w/r-$rv"
	standin_rpm "$rv" "$w/r-$rv"
	release_sums "$rv" "$w/r-$rv"
done

# ---- 1. the series
series=$w/series
cp "$w/a.pub" "$w/first.pub" # the key file of a client that installed at the first release
GNUPGHOME=$w/a-admin gpg --batch --armor --export "$(cat "$w/a.sub1")!" >"$w/a1.pub"
want_ver=1.2.0 want_deb=$w/r-1.2.0/werbot_1.2.0_$arch.deb
build "$series" a 1 "$w/r-1.2.0" || fail "release 1.2.0: pkg-repo.sh exited with $?"
accept "release 1.2.0" "$series" "$w/first.pub"
want_ver=1.3.0 want_deb=$w/r-1.3.0/werbot_1.3.0_$arch.deb
build "$series" a 1 "$w/r-1.3.0" || fail "release 1.3.0: pkg-repo.sh exited with $?"
accept "release 1.3.0, the first gpg.key" "$series" "$w/first.pub"
sums "$series" | LC_ALL=C sort >"$w/s2"
build "$series" a 2 "$w/r-1.2.1" || fail "release 1.2.1 with the second subkey: pkg-repo.sh exited with $?"
accept "patch 1.2.1 of the older minor, signed by the second subkey, the first gpg.key" "$series" "$w/first.pub"
sums "$series" | LC_ALL=C sort >"$w/s3"
[ -z "$(LC_ALL=C comm -23 "$w/s2" "$w/s3")" ] || fail "a later release changed a package that was published: $(LC_ALL=C comm -23 "$w/s2" "$w/s3")"
[ "$(wc -l <"$w/s3")" -eq $(($(wc -l <"$w/s2") + 3)) ] || fail "release 1.2.1 did not add its two debs and one rpm"
# every release stays installable, and the candidate is the highest version
for rv in 1.2.0 1.3.0 1.2.1; do
	rm -f "$v"/dl/*
	(cd "$v/dl" && apt_do apt-get download "werbot=$rv") >"$out" 2>&1 || fail "apt cannot download werbot=$rv: $(tail -n 2 "$out")"
	cmp "$v"/dl/werbot_*.deb "$w/r-$rv/werbot_${rv}_$arch.deb" || fail "werbot=$rv is another file than the release"
done
# which subkey signed what: the metadata and the new rpm the second, the old rpms the first
gpg --homedir "$v/gpg" --batch --verify "$series/apt/dists/stable/InRelease" 2>&1 | grep -q "$(cat "$w/a.sub2")" || fail "InRelease is not signed by the second subkey"
signed_by "$series" 1.2.0 a 1
signed_by "$series" 1.3.0 a 1
signed_by "$series" 1.2.1 a 2
echo "ok   series: 1.2.0, 1.3.0 and 1.2.1 installable, published files unchanged, signing subkeys as expected"
refuse "series, a client whose gpg.key lacks the second subkey" "$series" "$w/a1.pub" inrelease
# the same files and payload, another script: the digest of the header tells (a payload-only comparison does not)
mkdir "$w/r-post"
standin_rpm 1.2.0 "$w/r-post" other
refuse_script "a published rpm with the same payload and another script" "other content" "$w/r-post" a 1 "$(cat "$w/a.sub1")" "$w/a.pub" "$series"

# an rpm that our key signed, with the name of another release (the content of 1.3.0 under the listed name of 1.2.0)
cp -al "$series" "$w/q1"
rm -f "$w/q1/rpm/$rarch/werbot-1.2.0-1.$rarch.rpm"
cp "$series/rpm/$rarch/werbot-1.3.0-1.$rarch.rpm" "$w/q1/rpm/$rarch/werbot-1.2.0-1.$rarch.rpm"
refuse_script "an rpm that holds another package than its name says" "holds another package than its name" "$w/empty" a 1 "$(cat "$w/a.sub1")" "$w/a.pub" "$w/q1"

# ---- 2. a leaked first subkey
lk=$w/leak
want_ver=1.3.0 want_deb=$w/r-1.3.0/werbot_1.3.0_$arch.deb
build "$lk" c 1 "$w/r-1.2.0" || fail "leak: release 1.2.0: pkg-repo.sh exited with $?"
build "$lk" c 1 "$w/r-1.3.0" || fail "leak: release 1.3.0: pkg-repo.sh exited with $?"
accept "leak: two releases signed by the first subkey" "$lk" "$w/c.pub"
addsub c
revsub c 1
pubkey c "$w/c-rev.pub" # the whole key: the first subkey revoked, the second and the new reserve valid
c1=$(subfpr c 1) c2=$(subfpr c 2) c3=$(subfpr c 3)
GNUPGHOME=$w/c-admin gpg --batch --armor --export "$c2!" "$c3!" >"$w/c-valid.pub" # what the page publishes: the valid subkeys only
GNUPGHOME=$w/c-admin gpg --batch --armor --export "$c3!" >"$w/c-one.pub"
refuse "leak: a client with the new key file refuses what the revoked subkey signed" "$lk" "$w/c-valid.pub" inrelease
refuse_script "leak: rpm files of the revoked subkey, no PKG_RESIGN" "is not signed by the key" "$w/empty" c 2 "$c2" "$w/c-valid.pub" "$lk"
refuse_script "leak: the whole key with the revoked subkey" "holds a revoked subkey" "$w/empty" c 2 "$c2" "$w/c-rev.pub" "$lk"
mkdir "$w/orig" "$w/orig-one" "$w/orig-bad"
cp "$w/r-1.2.0"/*.rpm "$w/r-1.3.0"/*.rpm "$w/orig/"
cp "$w/r-1.2.0"/*.rpm "$w/orig-one/"
cp "$w/r-1.3.0"/*.rpm "$w/r-post"/*.rpm "$w/orig-bad/" # the 1.2.0 rpm with another script
resign() { (PKG_RESIGN=1 && export PKG_RESIGN && "$@"); }
resign refuse_script "PKG_RESIGN without the original of every release" "is not signed by the key" "$w/orig-one" c 2 "$c2" "$w/c-valid.pub" "$lk"
(PKG_RESIGN=0 && export PKG_RESIGN && refuse_script "PKG_RESIGN=0 is not re-signing" "is not signed by the key" "$w/orig" c 2 "$c2" "$w/c-valid.pub" "$lk")
resign refuse_script "PKG_RESIGN with an original of other content" "other content" "$w/orig-bad" c 2 "$c2" "$w/c-valid.pub" "$lk"
sums "$lk" | grep '\.deb$' >"$w/deb-before"
for rv in 1.2.0 1.3.0; do rpm --dbpath "$w/qdb" -qp --qf '%{SHA256HEADER}\n' "$lk/rpm/$rarch/werbot-$rv-1.$rarch.rpm" 2>/dev/null; done >"$w/hdr-before"
sums "$lk" | grep '\.rpm$' >"$w/rpm-before"
resign build "$lk" c 2 "$w/orig" "$w/c-valid.pub" || fail "leak: PKG_RESIGN: pkg-repo.sh exited with $?"
accept "leak: after PKG_RESIGN, the new key file" "$lk" "$w/c-valid.pub"
sums "$lk" | grep '\.deb$' | cmp - "$w/deb-before" || fail "PKG_RESIGN changed a deb"
for rv in 1.2.0 1.3.0; do rpm --dbpath "$w/qdb" -qp --qf '%{SHA256HEADER}\n' "$lk/rpm/$rarch/werbot-$rv-1.$rarch.rpm" 2>/dev/null; done | cmp - "$w/hdr-before" || fail "PKG_RESIGN changed the header of an rpm"
sums "$lk" | grep '\.rpm$' | cmp -s - "$w/rpm-before" && fail "PKG_RESIGN did not sign the rpm files again"
signed_by "$lk" 1.2.0 c 2
signed_by "$lk" 1.3.0 c 2
sums "$lk" >"$w/leak-sums"
build "$lk" c 2 "$w/orig" "$w/c-valid.pub" || fail "leak: a run without PKG_RESIGN afterwards: pkg-repo.sh exited with $?"
sums "$lk" | cmp - "$w/leak-sums" || fail "a run without PKG_RESIGN changed the files"
refuse_script "leak: a key file with one valid subkey" "no second signing subkey" "$w/empty" c 2 "$c3" "$w/c-one.pub" "$lk"

# ---- 3. the check of the key file, as the release workflow runs it for a stable tag
keyok() { sh "$mk" --check-key "$2" ${3:+"$3"} >"$w/k.out" 2>&1 || fail "$1: --check-key refuses it: $(cat "$w/k.out")"; echo "ok   $1"; }
keybad() {
	if sh "$mk" --check-key "$2" ${4:+"$4"} >"$w/k.out" 2>&1; then fail "$1: --check-key accepts it"; fi
	grep -q "$3" "$w/k.out" || fail "$1: no '$3' in: $(cat "$w/k.out")"
	echo "ok   $1 (refused: $3)"
}
: >"$w/empty.asc"
echo "not a key" >"$w/text.asc"
keyok "key file: two valid subkeys" "$w/a.pub" "$(cat "$w/a.sub2")"
keyok "key file: the valid subkeys only, after a leak" "$w/c-valid.pub" "$c2"
keybad "key file: empty" "$w/empty.asc" "not an armored public key"
keybad "key file: no key" "$w/text.asc" "not an armored public key"
keybad "key file: a secret key" "$w/a.sec1" "holds a secret key"
keybad "key file: one valid subkey" "$w/a1.pub" "no second signing subkey"
keybad "key file: a revoked subkey and two valid ones" "$w/c-rev.pub" "holds a revoked subkey" "$c2"
keybad "key file: the signing subkey is not in the file" "$w/c-valid.pub" "is not a valid signing subkey" "$c1"
keybad "key file: the signing subkey is of another key" "$w/a.pub" "is not a valid signing subkey" "$c2"

# ---- 4. the versions: from every package file, deb and rpm (an upload that stopped after the arm64 deb is a version)
vs() { sh "$mk" --versions "$1" | tr '\n' ' '; }
[ "$(vs "$series")" = "1.2.0 1.2.1 1.3.0 " ] || fail "versions of the series: $(vs "$series")"
cp -al "$series" "$w/ver1"
rm -f "$w/ver1/apt/pool/main/werbot_1.3.0_amd64.deb" "$w/ver1"/rpm/*/werbot-1.3.0-*
[ "$(vs "$w/ver1")" = "1.2.0 1.2.1 1.3.0 " ] || fail "a version with only its arm64 deb is missing: $(vs "$w/ver1")"
cp -al "$series" "$w/ver2"
rm -f "$w/ver2"/apt/pool/main/werbot_1.3.0_*.deb
[ "$(vs "$w/ver2")" = "1.2.0 1.2.1 1.3.0 " ] || fail "a version with only its rpm is missing: $(vs "$w/ver2")"
echo junk >"$w/ver2/rpm/notes.txt"
if sh "$mk" --versions "$w/ver2" >"$w/k.out" 2>&1; then fail "--versions accepts a file in the repository that is no package"; fi
grep -q "is not allowed in the repository" "$w/k.out" || fail "--versions: no 'is not allowed' in: $(cat "$w/k.out")"
[ -z "$(sh "$mk" --versions "$w/nothing")" ] || fail "--versions of no repository prints something"
echo "ok   versions of a repository: from every deb and rpm, a stray file stops it"
# a find that fails (not GNU: no -regextype) must not let a tree pass unseen
mkdir "$w/fakebin"
printf '#!/bin/sh\necho "find: fake failure" >&2\nexit 1\n' >"$w/fakebin/find"
chmod 755 "$w/fakebin/find"
if PATH="$w/fakebin:$PATH" sh "$mk" --versions "$series" >"$w/k.out" 2>&1; then fail "a failing find: --versions passes the tree"; fi
grep -q 'fake failure' "$w/k.out" || fail "a failing find: its error is hidden: $(cat "$w/k.out")"
grep -q 'the tree was not checked' "$w/k.out" || fail "a failing find: no stop text: $(cat "$w/k.out")"
echo "ok   a failing find stops the tree check and its error is shown"
