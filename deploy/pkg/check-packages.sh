#!/bin/sh
# Content of the deb and rpm packages that `make packages` builds. Run by `make pkg-check` in the
# tool image (dpkg-deb, rpm, rpm2archive and GNU tar).
#
#   check-packages.sh <dist-dir> <dir with the package sources of deploy/pkg>
#
# Four files must be there and nothing else of the two formats: werbot_<version>_{amd64,arm64}.deb
# and werbot-<version>-1.{x86_64,aarch64}.rpm. Each holds both binaries (built for its own
# architecture), the unit and the directory /etc/werbot, and the scripts and the unit are the files
# of the source tree.
set -eu

dist=${1:?usage: check-packages.sh <dist-dir> <package-source-dir>}
src=${2:?usage: check-packages.sh <dist-dir> <package-source-dir>}

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

unit=usr/lib/systemd/system/werbot-gateway.service

# the version is the one in the name of the amd64 deb
set -- "$dist"/werbot_*_amd64.deb
[ $# -eq 1 ] && [ -f "$1" ] || fail "want one werbot_<version>_amd64.deb in $dist"
ver=${1##*/werbot_}
ver=${ver%_amd64.deb}

want="werbot-$ver-1.aarch64.rpm werbot-$ver-1.x86_64.rpm werbot_${ver}_amd64.deb werbot_${ver}_arm64.deb"
have=$(for f in "$dist"/*.deb "$dist"/*.rpm; do [ -e "$f" ] && echo "${f##*/}"; done | LC_ALL=C sort | tr '\n' ' ')
[ "${have% }" = "$want" ] || fail "packages in $dist: want [$want], have [${have% }]"
echo "ok   four packages, version $ver"

# unpack <deb|rpm> <package> <dir>: the files in <dir>/root, the scripts of a deb in <dir>/ctl. One unpacking per
# package: the checks below read the files.
deb_unpack() {
	dpkg-deb -x "$1" "$2/root"
	dpkg-deb -e "$1" "$2/ctl"
}
rpm_unpack() {
	mkdir "$2/root"
	rpm2archive - <"$1" | tar -xz -C "$2/root"
}

# mode_of <path>: the mode column of ls -l, empty when the path is not there
mode_of() { stat -c %A "$1" 2>/dev/null || true; }

# elf_machine <file>: e_machine of an ELF binary, 2 bytes in hex
elf_machine() { od -An -tx1 -j18 -N2 "$1" | tr -d ' \n'; }

# check_package <deb|rpm> <package file> <arch name of the format> <e_machine of the binaries>
check_package() {
	kind=$1 pkg=$2 arch=$3 machine=$4 name=${2##*/}
	x=$(mktemp -d)
	"${kind}_unpack" "$pkg" "$x"
	r=$x/root

	for path in /usr/bin/werbot /usr/bin/werbot-server; do
		[ "$(mode_of "$r$path")" = "-rwxr-xr-x" ] || fail "$name: $path is not an executable file"
		got=$(elf_machine "$r$path")
		[ "$got" = "$machine" ] || fail "$name: $path has e_machine $got, want $machine"
	done
	[ "$(mode_of "$r/$unit")" = "-rw-r--r--" ] || fail "$name: /$unit is not a plain file"
	[ "$(mode_of "$r/etc/werbot")" = "drwxr-x---" ] || fail "$name: /etc/werbot is not a directory of mode 0750"
	# gateway.env belongs to the machine, install.sh writes it: the package must not own it
	[ ! -e "$r/etc/werbot/gateway.env" ] || fail "$name: the package owns /etc/werbot/gateway.env"

	# the gateway role lives in werbot-server since v1.1: the unit must start that binary
	grep -qx 'ExecStart=/usr/bin/werbot-server gateway' "$r/$unit" ||
		fail "$name: the packaged unit does not start werbot-server gateway"
	cmp -s "$r/$unit" "$src/werbot-gateway.service" || fail "$name: the unit differs from the source werbot-gateway.service"

	case $kind in
	deb)
		[ "$(dpkg-deb -f "$pkg" Package)" = werbot ] || fail "$name: package name"
		[ "$(dpkg-deb -f "$pkg" Architecture)" = "$arch" ] || fail "$name: architecture"
		[ "$(dpkg-deb -f "$pkg" Version)" = "$ver" ] || fail "$name: version"
		# ca-certificates: TLS to the server; passwd: useradd and groupadd of preinstall.sh
		for dep in ca-certificates passwd; do
			dpkg-deb -f "$pkg" Depends | grep -qw "$dep" || fail "$name: no dependency on $dep"
		done
		cmp "$x/ctl/preinst" "$src/preinstall.sh" || fail "$name: preinst differs from preinstall.sh"
		cmp "$x/ctl/postinst" "$src/postinstall.sh" || fail "$name: postinst differs from postinstall.sh"
		cmp "$x/ctl/prerm" "$src/preremove.sh" || fail "$name: prerm differs from preremove.sh"
		;;
	rpm)
		[ "$(rpm -qp --qf '%{NAME}' "$pkg")" = werbot ] || fail "$name: package name"
		[ "$(rpm -qp --qf '%{ARCH}' "$pkg")" = "$arch" ] || fail "$name: architecture"
		for dep in ca-certificates shadow-utils; do
			rpm -qpR "$pkg" | grep -qx "$dep" || fail "$name: no dependency on $dep"
		done
		[ "$(rpm -qp --qf '%{PREIN}' "$pkg")" = "$(cat "$src/preinstall.sh")" ] || fail "$name: %pre differs from preinstall.sh"
		[ "$(rpm -qp --qf '%{POSTIN}' "$pkg")" = "$(cat "$src/postinstall.sh")" ] || fail "$name: %post differs from postinstall.sh"
		[ "$(rpm -qp --qf '%{PREUN}' "$pkg")" = "$(cat "$src/preremove.sh")" ] || fail "$name: %preun differs from preremove.sh"
		;;
	esac
	rm -rf "$x"
	echo "ok   $name"
}

check_package deb "$dist/werbot_${ver}_amd64.deb" amd64 3e00
check_package deb "$dist/werbot_${ver}_arm64.deb" arm64 b700
check_package rpm "$dist/werbot-$ver-1.x86_64.rpm" x86_64 3e00
check_package rpm "$dist/werbot-$ver-1.aarch64.rpm" aarch64 b700

echo "pkg-check packages: ok"
