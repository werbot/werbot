#!/bin/sh
# Package post-install script, one file for deb (postinst) and rpm (%post).
#   deb: $1 = configure, $2 = the version configured before (empty on a first install)
#   rpm: $1 = 1 on a first install, 2 on an upgrade
# The unit is not enabled here: install.sh does that.
set -eu

upgrade=
case "${1:-}" in
configure) [ -z "${2:-}" ] || upgrade=1 ;;
2) upgrade=1 ;;
esac

# no systemd (container, chroot): nothing to reload
[ -d /run/systemd/system ] || exit 0

# the files are in place already: a failed systemctl must not fail the package
systemctl daemon-reload || echo "werbot: systemctl daemon-reload failed" >&2
[ -z "$upgrade" ] || systemctl try-restart werbot-gateway.service ||
	echo "werbot: systemctl try-restart werbot-gateway.service failed" >&2
exit 0
