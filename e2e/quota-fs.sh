#!/bin/sh
# The storage limits the file system keeps (SITEBIN_CONTAINER_QUOTA), on a
# real ext4 with project quotas. It mounts one, so it runs as root in a
# throw-away container:
#
#   docker run --rm --privileged -v "$PWD:/src" -w /src golang:1.27 sh e2e/quota-fs.sh
set -eu
command -v mkfs.ext4 > /dev/null || { apt-get update -qq; apt-get install -qq e2fsprogs; } > /dev/null 2>&1
truncate -s 600M /quota.img
mkfs.ext4 -q -O quota,project /quota.img
mkdir -p /quota
mount -o loop,prjquota /quota.img /quota
trap 'umount /quota' EXIT
SITEBIN_TEST_QUOTA_DIR=/quota go test ${GOTESTFLAGS:-} -count=1 -v -run 'TestQuota' ./internal/snapshots
