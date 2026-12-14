#!/usr/bin/env bash
# Checks that the sdk packages of HEAD are compatible with the frozen sdk v1
# (docs/sdk.md#compatibility).
#
#   APIDIFF='go run golang.org/x/exp/cmd/apidiff@<version>' scripts/sdk-apidiff.sh
#
# The base is SDK_BASE (any ref, for a manual check) or else the newest v1.*
# tag without a suffix, reachable from HEAD, whose docs/sdk.md has the line
# "Status: v1 (frozen)". Without one there is nothing to compare: exit 0.
# Every sdk package of the base but sdktest must exist in HEAD and have no
# incompatible change (apidiff -incompatible); otherwise exit 1.
set -euo pipefail

: "${APIDIFF:?set APIDIFF to the apidiff command (make sdk-apidiff sets it)}"
cd "$(dirname "${BASH_SOURCE[0]}")/.."

frozen_base() {
	local tag
	for tag in $(git tag --list 'v1.*' --sort=-v:refname | grep -v -- -); do
		if git merge-base --is-ancestor "$tag" HEAD &&
			grep -qx 'Status: v1 (frozen)' < <(git show "$tag:docs/sdk.md" 2>/dev/null); then
			echo "$tag"
			return
		fi
	done
}

base=${SDK_BASE:-$(frozen_base)}
if [[ -z $base ]]; then
	echo "sdk-apidiff: sdk v1 is not frozen in any tag yet"
	exit 0
fi

tmp=$(mktemp -d)
trap 'git worktree remove --force "$tmp/base" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
git worktree add --quiet --detach "$tmp/base" "$base"

failed=0
n=0
for pkg in $(cd "$tmp/base" && go list ./sdk/... | grep -v /sdktest); do
	n=$((n + 1))
	(cd "$tmp/base" && $APIDIFF -w "$tmp/$n.x" "$pkg")
	if ! go list "$pkg" >/dev/null 2>&1; then
		echo "sdk-apidiff: $pkg of $base is missing"
		failed=1
		continue
	fi
	out=$($APIDIFF -incompatible "$tmp/$n.x" "$pkg")
	if [[ -n $out ]]; then
		printf 'sdk-apidiff: %s is incompatible with %s:\n%s\n' "$pkg" "$base" "$out"
		failed=1
	fi
done
if [[ $failed == 0 ]]; then
	echo "sdk-apidiff: $n packages compatible with $base"
fi
exit "$failed"
