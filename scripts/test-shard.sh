#!/bin/sh
# Runs shard i of n of the tests of one package (see scripts/shard.sh):
#   test-shard.sh i/n package [go test flags]
# The list comes from go test -list, so Test, Example and Fuzz functions are in
# it. Every run splits the whole list and fails when a shard would be empty or
# the n shards together are not the list. An empty "i/n" runs the whole package.
set -eu
shard=$1 pkg=$2
shift 2
[ -n "$shard" ] || exec go test "$@" "$pkg"
split=$(dirname "$0")/shard.sh
sh "$split" "$shard" </dev/null # refuses a bad i/n
n=${shard#*/}
list=$(go test "$@" -list . "$pkg") || { printf '%s\n' "$list" >&2; exit 1; }
# one line for each name: go test -run takes both functions of a name that the
# package and its _test package share
list=$(printf '%s\n' "$list" | grep -E '^(Test|Example|Fuzz)' | awk '!seen[$0]++')
all=
k=1
while [ "$k" -le "$n" ]; do
	part=$(printf '%s\n' "$list" | sh "$split" "$k/$n")
	[ -n "$part" ] || { echo "shard $k/$n of $pkg is empty" >&2; exit 1; }
	all="$all$part
"
	k=$((k + 1))
done
[ "$(printf %s "$all" | sort)" = "$(printf '%s\n' "$list" | sort)" ] ||
	{ echo "the $n shards of $pkg are not its whole test list" >&2; exit 1; }
mine=$(printf '%s\n' "$list" | sh "$split" "$shard")
echo "shard $shard of $pkg: $(printf '%s\n' "$mine" | wc -l | tr -d ' ') of $(printf '%s\n' "$list" | wc -l | tr -d ' ') tests"
run=$(printf '%s\n' "$mine" | paste -sd'|' -)
exec go test "$@" -run "^($run)\$" "$pkg"
