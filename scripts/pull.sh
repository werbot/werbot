#!/bin/sh
# Pulls the images of a test stand before it starts, so that a registry that
# answers "retry-after" does not fail the job. Only the pull is tried again (4
# tries, 100 s of pauses in all); the start of the stand and the tests run once,
# after it. The last error of docker stands above the last line.
#   pull.sh docker compose <files> pull [service...]   the images of the services
#       that are missing and are not built; env <name>=<value>... may stand first.
#       Compose 2 asks the registry for an image with a digest even when it is
#       there: name the services when a part of the stand already runs
#   pull.sh <image or file>...   each image that is missing; a Dockerfile or a
#       compose file stands for its base images: FROM with a tag (one without
#       is a stage), the defaults of ARG BASE and BUILDER, BASE of the build args
set -u

docker version >/dev/null || exit # no daemon: another try does not help

try() { # try <command...>
	for pause in 10 30 60 ''; do
		"$@" && return
		rc=$?
		[ -n "$pause" ] || break
		echo "pull.sh: exit code $rc, trying again in $pause s: $*" >&2
		sleep "$pause"
	done
	echo "pull.sh: gave up after 4 tries, exit code $rc: $*" >&2
	exit "$rc"
}

case ${1-} in
docker | env)
	try "$@" --quiet --ignore-buildable --policy missing
	exit
	;;
esac
for arg; do
	[ ! -f "$arg" ] || arg=$(sed -nE 's/^FROM ([^ $]+:[^ $]+).*/\1/p; s/^ARG (BASE|BUILDER)=(.+)/\2/p; s/.*BASE: "([^"]+)".*/\1/p' "$arg")
	for image in $arg; do
		docker image inspect "$image" >/dev/null 2>&1 || try docker pull --quiet "$image"
	done
done
