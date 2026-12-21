#!/usr/bin/env bash
set -e

if [ $# -ne 2 ]; then
    echo "Invalid parameters" 1>&2
    exit 1
fi

IMG=$1
DIR=$2

IMG_CREATED_TIME=$(docker inspect --format='{{json .Metadata.LastTagTime}}' $IMG 2>/dev/null | tr -d '"')

if [ -z "$IMG_CREATED_TIME" ]; then
    echo "missing"
    exit 0
fi

IMG_CREATED_TS=$IMG_CREATED_TIME
# Docker reports LastTagTime in UTC ("...Z"); print the commit time in UTC too so the string comparison
# below is chronological regardless of the committer's timezone offset.
GIT_COMMIT_TS=$(TZ=UTC0 git log --date=iso-strict-local --pretty="format:%cd" -1 $DIR)

if [[ "$IMG_CREATED_TS" < "$GIT_COMMIT_TS" ]]; then
    echo "out-of-time"
else
    echo "ok"
fi

exit 0
