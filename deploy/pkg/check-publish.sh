#!/bin/sh
# Order and options of the upload of pkg-publish.sh, with a fake aws that records its arguments. Run by
# `make pkg-check` in the tool image. The filters themselves are the AWS CLI's: they are not tested here.
#
#   check-publish.sh <pkg-publish.sh>
set -eu

pub=${1:?usage: check-publish.sh <pkg-publish.sh>}
fail() {
	echo "FAIL: $*" >&2
	exit 1
}

w=$(mktemp -d)
trap 'rm -rf "$w"' EXIT
mkdir -p "$w/bin" "$w/repo/apt/dists/stable" "$w/repo/apt/pool" "$w/repo/rpm"
echo key >"$w/repo/gpg.key"
cat >"$w/bin/aws" <<'AWS'
#!/bin/sh
echo "$*" >>"$AWS_LOG"
AWS
chmod 755 "$w/bin/aws"
export AWS_LOG="$w/log" PKG_S3_ENDPOINT=https://s3.example.test

# the script refuses a directory that is no repository, and runs aws for nothing then
: >"$AWS_LOG"
if PATH="$w/bin:$PATH" sh "$pub" "$w" s3://bucket 2>/dev/null; then fail "a directory without a repository was published"; fi
[ ! -s "$AWS_LOG" ] || fail "aws ran for a directory without a repository"

PATH="$w/bin:$PATH" sh "$pub" "$w/repo" s3://bucket/ || fail "pkg-publish.sh exited with $?"
n=0
want() { # <what the call must contain> <what it is>
	n=$((n + 1))
	sed -n "${n}p" "$AWS_LOG" | grep -qF -- "$1" || fail "call $n is not $2: $(sed -n "${n}p" "$AWS_LOG")"
}
e='--endpoint-url https://s3.example.test s3'
want "$e sync $w/repo/apt/pool s3://bucket/apt/pool" "the upload of the deb files"
want "$e sync $w/repo/rpm s3://bucket/rpm --exclude */repodata/*" "the upload of the rpm files"
want "$e sync $w/repo/apt/dists s3://bucket/apt/dists --exclude stable/Release" "the upload of the apt indexes"
want "$e sync $w/repo/apt/dists s3://bucket/apt/dists --exclude * --include stable/Release" "the upload of Release, InRelease and Release.gpg, right after the indexes"
want "$e sync $w/repo/rpm s3://bucket/rpm --exclude * --include */repodata/* --exclude */repodata/repomd.xml*" "the upload of the repodata"
want "$e sync $w/repo/rpm s3://bucket/rpm --exclude * --include */repodata/repomd.xml*" "the upload of repomd.xml"
want "$e cp $w/repo/gpg.key s3://bucket/gpg.key" "the upload of gpg.key"
[ "$(wc -l <"$AWS_LOG")" -eq 7 ] || fail "want 7 calls of aws, got $(wc -l <"$AWS_LOG")"
# no pass deletes, and the metadata is revalidated by caches while the packages are not touched by that
grep -qE -- '--delete| rm | mv ' "$AWS_LOG" && fail "a call deletes or moves"
[ "$(grep -c -- '--cache-control no-cache' "$AWS_LOG")" -eq 4 ] || fail "the four metadata calls must carry --cache-control no-cache"
sed -n '1,2p' "$AWS_LOG" | grep -q -- '--cache-control' && fail "the package calls carry --cache-control"
echo "pkg-check publish: ok"
