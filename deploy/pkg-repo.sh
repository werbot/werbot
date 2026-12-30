#!/bin/sh
# Builds the signed APT and YUM repositories of pkg.werbot.com.
#
#   pkg-repo.sh <packages-dir> <repo-dir> <signing-subkey> <public-key-file> <checksums-dir>
#   pkg-repo.sh --check-key <public-key-file> [<signing-subkey>]
#   pkg-repo.sh --versions <repo-dir>
#
# <packages-dir> holds the new werbot_*.deb and werbot-*.rpm of one release. <repo-dir> is the
# repository as it stands: the copy of the bucket, or an empty directory on the first run.
# <signing-subkey> is the fingerprint of the signing subkey that is in the keyring of the current
# GNUPGHOME (it signs with exactly that subkey, not with the newest one). <public-key-file> is the
# armored public key as a whole, with the signing subkey and at least one more valid one: it becomes
# gpg.key, so a client that fetched gpg.key once trusts every later subkey without any action.
#
# Trust: the root is the GitHub releases, not the bucket (a person with write access to the bucket must
# not get a package signed), and the whole tree of <repo-dir> is hostile input. Allowed below apt/pool and
# rpm are only the directories, apt/pool/main/werbot_<version>_<amd64|arm64>.deb and
# rpm/<arch>/werbot-<version>-1.<arch>.rpm as regular files with plain characters, and rpm/<arch>/repodata;
# everything else stops the run. Before anything is signed or changed, every deb must match the sha256 in
# <checksums-dir>/<version>.txt, the checksums.txt of the GitHub release of that version (the release job
# downloads them, this script uses no network), every rpm must be listed there by name and verify with
# `rpm -K` against <public-key-file>. The metadata is built from nothing old (apt/dists and the repodata
# directories are removed first): the old signed Packages or primary.xml are no reference. A new rpm comes
# from the release job, which has checked it against the signed checksums.txt of its tag.
#
# A published package never changes. A file that the repository holds already stays as it is (an
# rpm there is signed, the new one is not: they are compared by the digests of header and payload, which
# signing does not touch); the same name with other content is an error. Nothing is ever removed, so an
# older release stays installable. The metadata is rebuilt and signed on every run, so a run without new
# packages (a rerun after a failure, or a new signing subkey) is a normal use.
#
# The one exception, on purpose: PKG_RESIGN=1 (only the value 1) signs the rpm files again, after the signing key was
# revoked (rpm refuses a file that a revoked subkey signed). <packages-dir> then holds the rpm files of
# the GitHub releases, unsigned; each one that is in <repo-dir> with the same header and payload digests
# is replaced by itself, signed with <signing-subkey>. Another content is an error as before; an rpm of
# <repo-dir> without its original must verify as usual. The debs stay as they are.
#
# --check-key only checks the public key file (a stable tag needs a valid one; needs gpg and nothing else).
# --versions prints the versions of the packages in <repo-dir>, one per line, after the check of the tree.
#
# Layout of <repo-dir>:
#   gpg.key                                     public key, ASCII armor
#   apt/pool/main/*.deb
#   apt/dists/stable/{Release,InRelease,Release.gpg}
#   apt/dists/stable/main/binary-{amd64,arm64}/Packages{,.gz}
#   rpm/{x86_64,aarch64}/*.rpm
#   rpm/{x86_64,aarch64}/repodata/{repomd.xml,repomd.xml.asc,...}
#
# Needs apt-ftparchive (apt-utils), createrepo_c, rpm (rpm, rpmsign) and gpg. No network.
set -eu

die() {
	echo "pkg-repo: $*" >&2
	exit 1
}
usage() {
	echo "usage: $0 <packages-dir> <repo-dir> <signing-subkey> <public-key-file> <checksums-dir>" >&2
	echo "       $0 --check-key <public-key-file> [<signing-subkey>]" >&2
	echo "       $0 --versions <repo-dir>" >&2
	exit 2
}

# check_key <public-key-file> [<subkey>]: an armored public key, never a secret one, without a revoked subkey (rpm
# 4.16 cannot import such a file: after a leak export the valid subkeys only), with at least two valid signing
# subkeys (not expired), and <subkey> among them. Sets $subkeys.
check_key() {
	[ -f "$1" ] || die "$1 is not a file"
	if grep -q '^-----BEGIN PGP PRIVATE KEY BLOCK-----' "$1"; then die "$1 holds a secret key: only the public key belongs in the repository"; fi
	grep -q '^-----BEGIN PGP PUBLIC KEY BLOCK-----' "$1" || die "$1 is not an armored public key"
	colons=$(gpg --batch --show-keys --with-colons "$1")
	if printf '%s\n' "$colons" | awk -F: '/^sub:/ && $2 ~ /r/ { f = 1 } END { exit !f }'; then
		die "$1 holds a revoked subkey: export the valid subkeys only, gpg --armor --export '<subkey>!' ... (rpm of RHEL 9 cannot import a file with a revoked one)"
	fi
	subkeys=$(printf '%s\n' "$colons" |
		awk -F: '/^sub:/ { s = ($2 !~ /e/ && $12 ~ /s/) } /^fpr:/ && s { print $10; s = 0 }')
	[ "$(printf '%s\n' "$subkeys" | grep -c .)" -ge 2 ] ||
		die "$1 holds fewer than two valid signing subkeys: no second signing subkey, a rotation would break the clients"
	[ -z "${2:-}" ] || printf '%s\n' "$subkeys" | grep -qx "$2" || die "$2 is not a valid signing subkey of $1"
}

# check_tree <repo-dir>: stops on every file that is not allowed (see the top), symlinks included
check_tree() {
	[ -d "$1" ] || return 0
	v='[0-9A-Za-z.+~]+'
	r=$1
	set --
	for d in apt/pool rpm; do
		if [ -e "$r/$d" ] || [ -L "$r/$d" ]; then set -- "$@" "$d"; fi
	done
	[ $# -gt 0 ] || return 0
	t=$(mktemp) || die "mktemp failed"
	# the error of find is not hidden: a find that does not know -regextype (not GNU) must not pass the tree unseen
	(cd "$r" && find "$@" -regextype posix-extended \
		! \( -type d -regex 'apt/pool|apt/pool/main|rpm|rpm/(x86_64|aarch64)' \) \
		! \( -type f -regex "apt/pool/main/werbot_${v}_(amd64|arm64)\\.deb" \) \
		! \( -type f -regex "rpm/x86_64/werbot-${v}-1\\.x86_64\\.rpm|rpm/aarch64/werbot-${v}-1\\.aarch64\\.rpm" \) \
		! -path 'rpm/*/repodata' ! -path 'rpm/*/repodata/*') >"$t" || {
		rm -f "$t"
		die "find failed on $r (GNU find is needed): the tree was not checked"
	}
	bad=$(head -n 1 "$t")
	rm -f "$t"
	[ -z "$bad" ] || die "$(printf '%s' "$bad" | tr -c '[:print:]' '?') is not allowed in the repository: only apt/pool/main/werbot_<version>_<amd64|arm64>.deb and rpm/<arch>/werbot-<version>-1.<arch>.rpm, regular files with plain characters, may be in it"
}

if [ "${1:-}" = --versions ]; then
	[ $# -eq 2 ] || usage
	check_tree "$2"
	[ -d "$2" ] && find "$2/apt/pool" "$2/rpm" -type f 2>/dev/null |
		sed -n -e 's#.*/werbot_\(.*\)_[^_]*\.deb$#\1#p' -e 's#.*/werbot-\(.*\)-1\.[^.]*\.rpm$#\1#p' | LC_ALL=C sort -u
	exit 0
fi
if [ "${1:-}" = --check-key ]; then
	{ [ $# -eq 2 ] || [ $# -eq 3 ]; } || usage
	check_key "$2" "${3:-}"
	exit 0
fi
[ $# -eq 5 ] || usage
pkgs=$1 repo=$2 key=$3 pub=$4 sums=$5

for tool in apt-ftparchive createrepo_c rpm rpm2cpio rpmsign gpg gzip sha256sum; do
	command -v "$tool" >/dev/null || die "$tool is not installed"
done
[ -d "$pkgs" ] || die "$pkgs is not a directory"
[ -d "$sums" ] || die "$sums is not a directory"
check_key "$pub" "$key"
gpg --batch --list-secret-keys --with-colons "$key!" | grep -q '^ssb:' || die "the secret subkey $key is not in the keyring"
resign=
[ "${PKG_RESIGN:-}" != 1 ] || resign=1

umask 022
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/rpmdb"

# gpg_sign <output> <mode and input>: signs a metadata file with SHA-512, for example
# gpg_sign Release.gpg --armor --detach-sign Release
gpg_sign() {
	out=$1
	shift
	gpg --batch --yes --local-user "$key!" --digest-algo SHA512 --output "$out" "$@"
}

# Every rpm call has --dbpath on a private directory: as a user without root, rpm prints database errors for /var/lib/rpm.
# It holds the public key too: rpm -K needs it.
rpm --dbpath "$tmp/rpmdb" --import "$pub" || die "rpm cannot import $pub"

# rpm_id <rpm>: what rpmsign does not change: the digest of the header and the digest of the payload
rpm_id() {
	h=$(rpm --dbpath "$tmp/rpmdb" -qp --qf '%{SHA256HEADER}' "$1" 2>/dev/null) && [ -n "$h" ] || die "cannot read $1"
	p=$(rpm2cpio "$1" 2>/dev/null | sha256sum) && [ -n "$p" ] || die "cannot read the payload of $1"
	echo "$h $p"
}

# 0. what the repository holds: nothing is signed or changed before this passes.
check_tree "$repo"
# listed <name> <version> [<sha256>]: the name (and, for a deb, the sha256) is in the checksums of its release
listed() {
	[ -f "$sums/$2.txt" ] || die "$1: no checksums of release $2 in $sums (no $2.txt): a package that no release has is not signed"
	if [ -n "${3:-}" ]; then
		grep -Fqx "$3  $1" "$sums/$2.txt" || die "$1 differs from the file of release $2 (it is not in $2.txt with this sha256): the repository is not signed"
	else
		awk -v n="$1" '$2 == n { f = 1 } END { exit !f }' "$sums/$2.txt" || die "$1 is not in the checksums of release $2: the repository is not signed"
	fi
}
# a deb must be the file of its GitHub release
find "$repo/apt/pool" -name '*.deb' 2>/dev/null | LC_ALL=C sort >"$tmp/list"
while read -r f; do
	n=${f##*/}
	v=${n#werbot_}
	listed "$n" "${v%_*.deb}" "$(sha256sum <"$f" | cut -d' ' -f1)"
done <"$tmp/list"
# an rpm must verify with the public key, and its name must be in the checksums of its release; a file that
# is replaced from its original anyway (PKG_RESIGN) need not
# check_rpms [skip [names]]: skip = 1 leaves out the rpm files that <packages-dir> holds too, names = 1 checks the names
check_rpms() {
	find "$repo/rpm" -name '*.rpm' 2>/dev/null | LC_ALL=C sort >"$tmp/list"
	while read -r f; do
		[ -z "${1:-}" ] || [ ! -e "$pkgs/${f##*/}" ] || continue
		n=${f##*/}
		v=${n#werbot-}
		if [ -n "${2:-}" ]; then
			listed "$n" "${v%-1.*.rpm}"
			# the name says which release it is, the header says what it is (a deb is the file of its release by sha256)
			h=$(rpm --dbpath "$tmp/rpmdb" -qp --qf '%{NAME}-%{VERSION}-%{RELEASE}.%{ARCH}.rpm' "$f" 2>/dev/null) || h=
			[ "$h" = "$n" ] || die "$n holds another package than its name says (the header says '$h')"
		fi
		o=$(rpm --dbpath "$tmp/rpmdb" -K "$f" 2>&1) || true
		case "$o" in
		*"signatures OK"*) ;;
		*) die "${f##*/} in the repository is not signed by the key of $pub: $(echo "$o" | tail -n 2 | tr '\n' ' ')(after a revoked signing key: PKG_RESIGN=1 with the original rpm files of the releases)" ;;
		esac
	done <"$tmp/list"
}
check_rpms "$resign" 1

mkdir -p "$repo/apt/pool/main" "$repo/rpm/x86_64" "$repo/rpm/aarch64"

# 1. new packages. Only a new rpm file is signed, and old ones only with PKG_RESIGN.
for f in "$pkgs"/*.deb; do
	[ -e "$f" ] || continue
	dst=$repo/apt/pool/main/${f##*/}
	if [ -e "$dst" ]; then
		cmp -s "$f" "$dst" || die "${f##*/} is in the repository with other content: a published package never changes, release a new version"
		continue
	fi
	cp "$f" "$dst"
done
for f in "$pkgs"/*.rpm; do
	[ -e "$f" ] || continue
	arch=$(rpm --dbpath "$tmp/rpmdb" -qp --qf '%{ARCH}' "$f")
	case "$arch" in
	x86_64 | aarch64) ;;
	*) die "$f: unsupported architecture '$arch'" ;;
	esac
	dst=$repo/rpm/$arch/${f##*/}
	if [ -e "$dst" ]; then
		new=$(rpm_id "$f")
		old=$(rpm_id "$dst")
		[ "$new" = "$old" ] || die "${f##*/} is in the repository with other content: a published package never changes, release a new version"
		[ -n "$resign" ] || continue
		rm -f "$dst" # not in place: the file may share its inode with a copy of the repository
	fi
	cp "$f" "$dst"
	# __gpg: the path that rpm was built with may not exist (Ubuntu 24.04), the gpg of $PATH does
	rpmsign --dbpath "$tmp/rpmdb" --define "__gpg $(command -v gpg)" --define "_gpg_name $key!" --addsign "$dst"
done
check_rpms
check_tree "$repo"

# 2. The metadata is built from nothing old: a published index or primary.xml is not a reference (createrepo_c --update
#    would take over its entries, apt-ftparchive lists every file in dists). APT first, then YUM.
rm -rf "$repo/apt/dists" "$repo/rpm/x86_64/repodata" "$repo/rpm/aarch64/repodata"
# one Packages index per architecture (apt-ftparchive keeps "all" packages in each), then a
#    Release that lists the indexes with their hashes, signed twice (InRelease, Release + Release.gpg)
apt="$repo/apt"
dist="$apt/dists/stable"
for arch in amd64 arm64; do
	d="$dist/main/binary-$arch"
	mkdir -p "$d"
	(cd "$apt" && apt-ftparchive -o APT::FTPArchive::Architecture="$arch" packages pool/main) >"$tmp/Packages"
	gzip -9 -n -c "$tmp/Packages" >"$tmp/Packages.gz"
	mv "$tmp/Packages" "$tmp/Packages.gz" "$d/"
done
rm -f "$dist/Release" "$dist/InRelease" "$dist/Release.gpg"
(cd "$dist" && apt-ftparchive \
	-o APT::FTPArchive::Release::Origin=Werbot \
	-o APT::FTPArchive::Release::Label=Werbot \
	-o APT::FTPArchive::Release::Suite=stable \
	-o APT::FTPArchive::Release::Codename=stable \
	-o APT::FTPArchive::Release::Architectures="amd64 arm64" \
	-o APT::FTPArchive::Release::Components=main \
	release .) >"$tmp/Release"
mv "$tmp/Release" "$dist/Release"
gpg_sign "$dist/InRelease" --clearsign "$dist/Release"
gpg_sign "$dist/Release.gpg" --armor --detach-sign "$dist/Release"

# YUM: repodata per architecture, repomd.xml signed (repo_gpgcheck=1). gzip and no sqlite databases: the defaults of createrepo_c
# for both depend on its version
for arch in x86_64 aarch64; do
	d="$repo/rpm/$arch"
	createrepo_c --quiet --no-database --general-compress-type=gz "$d"
	gpg_sign "$d/repodata/repomd.xml.asc" --armor --detach-sign "$d/repodata/repomd.xml"
done

# 3. the public key as a whole, one file for APT (signed-by) and YUM (gpgkey)
rm -rf "$repo/gpg.key" # it may be anything in a copy of the bucket
cp "$pub" "$repo/gpg.key"
