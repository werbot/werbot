#!/bin/sh
# Package pre-remove script, one file for deb (prerm) and rpm (%preun).
#   deb: $1 = remove | upgrade | deconfigure | failed-upgrade
#   rpm: $1 = 0 on removal, 1 on an upgrade
# Only a removal stops the gateway: an upgrade restarts it in postinstall.sh.
set -eu

case "${1:-}" in
remove | 0) ;;
*) exit 0 ;;
esac

[ -d /run/systemd/system ] || exit 0
systemctl disable --now werbot-gateway.service ||
	echo "werbot: systemctl disable --now werbot-gateway.service failed" >&2
exit 0
