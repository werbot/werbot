#!/bin/sh
# Prints the lines of stdin that belong to shard i of n (argument "i/n", i from
# 1 to n): the line numbered k (from 1) is in shard i when k mod n == i mod n.
# No argument prints every line. Used by make fuzz FUZZ_SHARD and
# make e2e-cluster CLUSTER_SHARD to split a list over CI runners.
set -eu
[ $# -eq 0 ] || [ -z "$1" ] && exec cat
case $1 in
[1-9]*/[1-9]*) ;;
*) echo "bad shard $1 (want i/n)" >&2; exit 2 ;;
esac
i=${1%/*}
n=${1#*/}
[ "$i" -le "$n" ] || { echo "bad shard $1 (i must not exceed n)" >&2; exit 2; }
awk -v i="$i" -v n="$n" 'NR % n == i % n'
