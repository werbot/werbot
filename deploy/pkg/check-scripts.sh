#!/bin/sh
# Behaviour of the package scripts. Run by `make pkg-check` as root in the throwaway tool container:
# preinstall.sh creates a system user, so the script refuses to run anywhere else.
#
#   check-scripts.sh <dir with preinstall.sh, postinstall.sh and preremove.sh>
#
# A fake systemctl records its arguments. Every script runs under dash (/bin/sh of Debian, where
# deb scripts run) and under bash (/bin/sh of Rocky, where rpm scripts run), with the arguments
# deb and rpm pass.
set -eu

src=${1:?usage: check-scripts.sh <dir>}
if [ "$(id -u)" -ne 0 ] || { [ ! -f /.dockerenv ] && [ ! -f /run/.containerenv ]; }; then
	echo "check-scripts: run it as root inside a throwaway container (make pkg-check)" >&2
	exit 1
fi

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

w=$(mktemp -d)
log=$w/systemctl.log
trap 'rm -rf "$w"; rmdir /run/systemd/system /run/systemd 2>/dev/null || true' EXIT
mkdir "$w/bin"
cat >"$w/bin/systemctl" <<'EOF'
#!/bin/sh
echo "$*" >>"$SYSTEMCTL_LOG"
[ -z "${SYSTEMCTL_FAIL:-}" ] || exit 1
EOF
chmod 0755 "$w/bin/systemctl"

# calls <name> <want: systemctl calls joined by "|"> <script> [argument...]
calls() {
	name=$1 want=$2 script=$3
	shift 3
	for shell in sh bash; do
		: >"$log"
		PATH="$w/bin:$PATH" SYSTEMCTL_LOG=$log "$shell" "$src/$script" "$@" ||
			fail "$name ($shell): $script exited with $?"
		got=$(tr '\n' '|' <"$log")
		[ "${got%|}" = "$want" ] || fail "$name ($shell): want [$want], got [${got%|}]"
	done
	echo "ok   $name"
}

# 1. preinstall.sh: the user of the unit
! getent passwd werbot >/dev/null || fail "the container has the user werbot already"
for shell in sh bash; do
	"$shell" "$src/preinstall.sh" install || fail "preinstall ($shell) exited with $?"
done
uid=$(id -u werbot) || fail "preinstall did not create the user werbot"
IFS=: read -r _ _ _ gid _ home login <<EOF
$(getent passwd werbot)
EOF
[ "$home" = /var/lib/werbot ] || fail "home of werbot is $home"
[ "$login" = /usr/sbin/nologin ] || fail "shell of werbot is $login"
[ "$(getent group werbot | cut -d: -f3)" = "$gid" ] || fail "the primary group of werbot is not the group werbot"
[ ! -e /var/lib/werbot ] || fail "preinstall created /var/lib/werbot: the unit does it (StateDirectory)"
sh "$src/preinstall.sh" upgrade || fail "preinstall on upgrade exited with $?"
[ "$(id -u werbot)" = "$uid" ] || fail "a second run changed the uid of werbot"
echo "ok   preinstall: user werbot (uid $uid), home /var/lib/werbot, nologin; a second run changes nothing"

# 2. systemd is running: the calls per action
mkdir -p /run/systemd/system
calls "postinstall deb, first install" "daemon-reload" postinstall.sh configure
calls "postinstall deb, upgrade" "daemon-reload|try-restart werbot-gateway.service" postinstall.sh configure 1.2.0
calls "postinstall rpm, first install" "daemon-reload" postinstall.sh 1
calls "postinstall rpm, upgrade" "daemon-reload|try-restart werbot-gateway.service" postinstall.sh 2
calls "preremove deb, remove" "disable --now werbot-gateway.service" preremove.sh remove
calls "preremove rpm, erase" "disable --now werbot-gateway.service" preremove.sh 0
calls "preremove deb, upgrade" "" preremove.sh upgrade
calls "preremove deb, deconfigure" "" preremove.sh deconfigure
calls "preremove deb, failed-upgrade" "" preremove.sh failed-upgrade
calls "preremove rpm, upgrade" "" preremove.sh 1

# a failing systemctl does not fail the package
export SYSTEMCTL_FAIL=1
calls "postinstall, systemctl fails" "daemon-reload|try-restart werbot-gateway.service" postinstall.sh 2
calls "preremove, systemctl fails" "disable --now werbot-gateway.service" preremove.sh 0
unset SYSTEMCTL_FAIL

# 3. no systemd: the same arguments as above call nothing
rmdir /run/systemd/system
calls "postinstall without systemd" "" postinstall.sh configure 1.2.0
calls "preremove without systemd" "" preremove.sh remove

echo "pkg-check scripts: ok"
