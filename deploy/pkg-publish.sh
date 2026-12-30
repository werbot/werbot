#!/bin/sh
# Publishes a repository built by pkg-repo.sh to an S3-compatible bucket, in two passes.
#
#   pkg-publish.sh <repo-dir> <s3-url>        for example: pkg-publish.sh repo s3://bucket
#
# Needs the aws CLI, PKG_S3_ENDPOINT (the endpoint of the store) and the credentials the CLI reads
# (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY). The key needs list, read and write rights on the bucket
# and no delete right: the script never deletes anything.
#
# Pass 1 uploads the packages: the metadata in the bucket does not name them yet. Pass 2 uploads the
# metadata, each side with the files that sign it right after its indexes; clients and caches
# revalidate these. A run that stops between the passes is repaired by running it again.
set -eu

[ $# -eq 2 ] && [ -n "${PKG_S3_ENDPOINT:-}" ] || {
	echo "usage: PKG_S3_ENDPOINT=<endpoint> $0 <repo-dir> <s3-url>" >&2
	exit 2
}
repo=$1 dst=${2%/}
[ -f "$repo/gpg.key" ] && [ -d "$repo/apt/dists/stable" ] && [ -d "$repo/rpm" ] || {
	echo "pkg-publish: $repo is not a repository built by pkg-repo.sh" >&2
	exit 1
}

s3() { aws --endpoint-url "$PKG_S3_ENDPOINT" s3 "$@" --only-show-errors; }
meta() { s3 "$@" --cache-control no-cache; }

# pass 1: packages
s3 sync "$repo/apt/pool" "$dst/apt/pool"
s3 sync "$repo/rpm" "$dst/rpm" --exclude '*/repodata/*'
# pass 2, APT: the indexes, then at once the files that sign them (apt refuses a changed index until then)
meta sync "$repo/apt/dists" "$dst/apt/dists" --exclude 'stable/Release' --exclude 'stable/InRelease' --exclude 'stable/Release.gpg'
meta sync "$repo/apt/dists" "$dst/apt/dists" --exclude '*' --include 'stable/Release' --include 'stable/InRelease' --include 'stable/Release.gpg'
# pass 2, YUM: the repodata, then repomd.xml and its signature, which name them
meta sync "$repo/rpm" "$dst/rpm" --exclude '*' --include '*/repodata/*' --exclude '*/repodata/repomd.xml*'
meta sync "$repo/rpm" "$dst/rpm" --exclude '*' --include '*/repodata/repomd.xml*'
s3 cp "$repo/gpg.key" "$dst/gpg.key" --cache-control max-age=300
