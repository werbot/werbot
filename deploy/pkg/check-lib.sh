#!/bin/sh
# shellcheck disable=SC2154
# Shared by check-repo.sh and check-rotation.sh (sourced, never run on its own): throwaway keys, stand-in packages, and verify(),
# which does what a client does with a repository.
#
# verify <repo> <public key file>: gpg on the three signed metadata files, rpm on the signature of every rpm,
# and apt-get itself (signed-by, a file: source of its own, no other source) for update, policy and
# download of the candidate. It returns 0 when a client accepts the repository, else 1 and the refusing step
# in $why and the output of that step in $out. The candidate must be $want_ver and its deb the file
# $want_deb. Steps: import, inrelease, release-gpg, repomd-<arch>, rpm-import, rpm-sig, apt-update,
# apt-policy, apt-download.

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# newkey <name> <bits>: a throwaway key like the release key: a primary key that only certifies and two
# signing subkeys. Files in $w: <name>.pub (the whole public key), <name>.fpr (primary), <name>.sub1 and
# <name>.sub2 (fingerprints of the subkeys); the homes <name>-ci1 and <name>-ci2 hold the secret of one subkey
# only, as the release job has it.
newkey() {
	n=$1
	export GNUPGHOME="$w/$n-admin"
	mkdir -m 700 "$GNUPGHOME"
	gpg --batch --quiet --pinentry-mode loopback --passphrase '' \
		--quick-generate-key "Werbot test $n <$n@example.test>" "rsa$2" cert never
	f=$(gpg --batch --list-keys --with-colons | awk -F: '/^fpr:/ { print $10; exit }')
	gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-add-key "$f" "rsa$2" sign 2y
	gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-add-key "$f" "rsa$2" sign 3y
	echo "$f" >"$w/$n.fpr"
	gpg --batch --armor --export "$f" >"$w/$n.pub"
	for k in 1 2; do
		s=$(gpg --batch --list-keys --with-colons | awk -F: -v k="$k" '/^sub:/ { c++ } c == k && /^fpr:/ { print $10; exit }')
		echo "$s" >"$w/$n.sub$k"
		gpg --batch --pinentry-mode loopback --passphrase '' --armor --export-secret-subkeys "$s!" >"$w/$n.sec$k"
		export GNUPGHOME="$w/$n-ci$k"
		mkdir -m 700 "$GNUPGHOME"
		gpg --batch --quiet --import "$w/$n.sec$k"
		gpgconf --kill gpg-agent
		export GNUPGHOME="$w/$n-admin"
	done
	unset GNUPGHOME
}

# release_sums <version> <packages dir>: the checksums.txt of that release, as pkg-repo.sh gets them from GitHub
release_sums() {
	mkdir -p "$w/checks"
	(cd "$2" && sha256sum ./*.deb ./*.rpm | sed 's#  \./#  #') >"$w/checks/$1.txt"
}

# build <repo dir> <key name> <subkey 1|2> <packages dir> [<public key file>]: pkg-repo.sh as the release job
# runs it (the checksums of the releases in $w/checks); PKG_RESIGN passes through
build() {
	GNUPGHOME=$w/$2-ci$3 sh "$mk" "$4" "$1" "$(cat "$w/$2.sub$3")" "${5:-$w/$2.pub}" "$w/checks" >"$w/build.log" 2>&1 || {
		cat "$w/build.log" >&2
		return 1
	}
}

# treesum <dir>: one digest for the name and content of every file
treesum() { (cd "$1" && find . -type f | LC_ALL=C sort | xargs sha256sum | sha256sum); }

# refuse_script <name> <text> <packages dir> <key name> <home subkey> <subkey fingerprint> <public key file> [<repo> [<checksums dir>]]:
# pkg-repo.sh must stop with <text> and leave the repository ($repo unless given) as it was
refuse_script() {
	r=${8:-$repo}
	before=$(treesum "$r")
	if (GNUPGHOME=$w/$4-ci$5 sh "$mk" "$3" "$r" "$6" "$7" "${9:-$w/checks}") >"$w/b.out" 2>&1; then fail "$1: pkg-repo.sh accepts it"; fi
	grep -q "$2" "$w/b.out" || fail "$1: no '$2' in: $(tail -n 2 "$w/b.out")"
	[ "$(treesum "$r")" = "$before" ] || fail "$1: the repository changed"
	echo "ok   $1 (refused: $2)"
}

# addsub <name>: a third signing subkey; revsub <name> <n>: revokes the nth subkey; subfpr <name> <n>: its
# fingerprint; pubkey <name> <file>: the public key as it stands now (all in the admin home of the key)
addsub() {
	GNUPGHOME=$w/$1-admin gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-add-key "$(cat "$w/$1.fpr")" rsa2048 sign 3y >/dev/null 2>&1
}
revsub() {
	printf 'key %s\nrevkey\ny\n0\n\ny\nsave\n' "$2" |
		GNUPGHOME=$w/$1-admin gpg --batch --quiet --pinentry-mode loopback --passphrase '' --command-fd 0 --edit-key "$(cat "$w/$1.fpr")" >/dev/null 2>&1
}
subfpr() { GNUPGHOME=$w/$1-admin gpg --batch --list-keys --with-colons | awk -F: -v k="$2" '/^sub:/ { c++ } c == k && /^fpr:/ { print $10; exit }'; }
pubkey() { GNUPGHOME=$w/$1-admin gpg --batch --armor --export "$(cat "$w/$1.fpr")" >"$2"; }

# signed_by <repo> <version> <key name> <n>: the rpm of that release, for this machine, carries the signature of
# subkey n of that key
signed_by() {
	rpm --dbpath "$w/qdb" -qp --qf '%{RSAHEADER:pgpsig}\n' "$1/rpm/$rarch/werbot-$2-1.$rarch.rpm" 2>/dev/null |
		grep -qi "Key ID $(cut -c25- "$w/$3.sub$4")" || fail "werbot-$2 is not signed by subkey $4 of $3"
}

# init: a throwaway container and directory $w, removed at the end
init() {
	if [ "$(id -u)" -ne 0 ] || { [ ! -f /.dockerenv ] && [ ! -f /run/.containerenv ]; }; then
		echo "FAIL: run it as root inside a throwaway container (make pkg-repo-local)" >&2
		exit 1
	fi
	w=$(mktemp -d)
	trap 'rm -rf "$w"' EXIT
}

# standin_deb <version> <dir>, standin_rpm <version> <dir> [<post script text>]: tiny packages named werbot, for
# the series of releases (the real ones are 30 MB each). The rpm is for the architecture of this machine.
standin_deb() {
	for a in amd64 arm64; do
		d=$(mktemp -d "$w/sd.XXXXXX")
		mkdir -p "$d/DEBIAN" "$d/usr/share/werbot-standin"
		printf 'Package: werbot\nVersion: %s\nArchitecture: %s\nMaintainer: test <test@example.test>\nDescription: stand-in\n' "$1" "$a" >"$d/DEBIAN/control"
		echo "$1" >"$d/usr/share/werbot-standin/version"
		dpkg-deb --root-owner-group --build "$d" "$2/werbot_${1}_$a.deb" >/dev/null || fail "dpkg-deb could not build the stand-in $1 $a"
	done
}
standin_rpm() {
	d=$(mktemp -d "$w/sr.XXXXXX")
	cat >"$d/w.spec" <<SPEC
Name: werbot
Version: $1
Release: 1
Summary: stand-in
License: AGPL-3.0-only
BuildArch: $(rpm --eval %_arch)
%description
stand-in for tests
%install
mkdir -p %{buildroot}/usr/share/werbot-standin
echo $1 > %{buildroot}/usr/share/werbot-standin/version
${3:+%post
echo $3}
%files
/usr/share/werbot-standin/version
SPEC
	rpmbuild -bb --define "_topdir $d/top" --define "_rpmdir $d/out" "$d/w.spec" >"$d/log" 2>&1 || {
		cat "$d/log" >&2
		fail "rpmbuild could not build the stand-in $1"
	}
	cp "$d"/out/*/*.rpm "$2/"
}

# step <name> <command...>: the command's output stays in $out; a failure names the step in $why
step() {
	name=$1
	shift
	"$@" >"$out" 2>&1 || {
		why=$name
		return 1
	}
}

# apt_do <apt command> <arguments...>: apt with the one source of $v, state and cache in $v
apt_do() {
	cmd=$1
	shift
	"$cmd" -o "Dir::Etc::sourcelist=$v/sources.list" -o Dir::Etc::sourceparts=- \
		-o "Dir::State::lists=$v/lists" -o "Dir::Cache=$v/cache" -o Debug::NoLocking=1 "$@"
}

# download: apt-get download werbot [=version] into $v/dl
download() ( cd "$v/dl" && apt_do apt-get download "$@" )

verify() {
	r=$1 v=$(mktemp -d "$w/v.XXXXXX") why=
	out=$v/out
	d=$r/apt/dists/stable
	mkdir -m 700 "$v/gpg"
	step import gpg --homedir "$v/gpg" --batch --quiet --import "$2" || return 1
	step inrelease gpg --homedir "$v/gpg" --batch --verify "$d/InRelease" || return 1
	step release-gpg gpg --homedir "$v/gpg" --batch --verify "$d/Release.gpg" "$d/Release" || return 1
	for a in x86_64 aarch64; do
		step "repomd-$a" gpg --homedir "$v/gpg" --batch --verify \
			"$r/rpm/$a/repodata/repomd.xml.asc" "$r/rpm/$a/repodata/repomd.xml" || return 1
	done
	mkdir -p "$v/rpmdb"
	step rpm-import rpm --dbpath "$v/rpmdb" --import "$2" || return 1
	for f in "$r"/rpm/*/*.rpm; do
		step rpm-sig rpm --dbpath "$v/rpmdb" -K "$f" || return 1
		grep -q 'signatures OK' "$out" || {
			why=rpm-sig
			return 1
		}
	done
	mkdir -p "$v/lists/partial" "$v/cache/archives/partial" "$v/dl"
	cp "$2" "$v/werbot.asc"
	echo "deb [signed-by=$v/werbot.asc] file://$r/apt stable main" >"$v/sources.list"
	step apt-update apt_do apt-get update || return 1
	# a bad index is an E: line; the exit status alone is not relied on
	if grep -q '^E:' "$out"; then
		why=apt-update
		return 1
	fi
	step apt-policy apt_do apt-cache policy werbot || return 1
	grep -q "Candidate: $want_ver\$" "$out" || {
		why=apt-policy
		return 1
	}
	step apt-download download werbot || return 1
	cmp "$v"/dl/werbot_*.deb "$want_deb" >"$out" 2>&1 || {
		why=apt-download
		return 1
	}
}

# accept <name> <repo> <key file> / refuse <name> <repo> <key file> <step> [text in the output]
accept() {
	verify "$2" "$3" || fail "$1: a client refuses it at $why: $(tail -n 3 "$out")"
	echo "ok   $1"
}
refuse() {
	if verify "$2" "$3"; then fail "$1: a client accepts it"; fi
	[ "$why" = "$4" ] || fail "$1: refused at $why, want $4: $(tail -n 3 "$out")"
	[ -z "${5:-}" ] || grep -q "$5" "$out" || fail "$1: no '$5' in: $(tail -n 3 "$out")"
	echo "ok   $1 (refused at $4)"
}

# flip <file>: changes one byte in the middle, on a file of its own (a clone shares inodes with the repository)
flip() {
	cp "$1" "$1.x" && mv -f "$1.x" "$1"
	pos=$(($(wc -c <"$1") / 2))
	b=$(od -An -tu1 -j"$pos" -N1 "$1" | tr -d ' ')
	printf '%b' "$(printf '\\0%03o' $((b ^ 1)))" | dd of="$1" bs=1 seek="$pos" conv=notrunc 2>/dev/null
}

# sums <repo>: sha256 and name of every package in the repository
sums() { (cd "$1" && find apt/pool rpm -name '*.deb' -o -name '*.rpm' | LC_ALL=C sort | xargs sha256sum); }
