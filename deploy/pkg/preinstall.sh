#!/bin/sh
# Package pre-install script, one file for deb (preinst: install | upgrade) and rpm (%pre: 1 | 2).
# It creates the system user of the gateway unit and nothing else.
set -eu

getent group werbot >/dev/null || groupadd --system werbot
getent passwd werbot >/dev/null || useradd --system --gid werbot \
	--home-dir /var/lib/werbot --no-create-home --shell /usr/sbin/nologin \
	--comment "Werbot gateway" werbot
