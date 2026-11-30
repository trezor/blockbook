#!/usr/bin/env bash
set -e

if [ $# -lt 2 ]; then
    echo "Missing arugments" 1>&2
    echo "Usage: $(basename $0) <backend|blockbook|all> <coin> [build opts]" 1>&2
    exit 1
fi

package=$1
coin=$2
shift 2

mkdir -p build
cp -r /src/build/templates build
cp -r /src/build/scripts build
cp -r /src/configs .
mkdir -p /go/src/github.com/trezor/blockbook/build && cp -r /src/build/tools /go/src/github.com/trezor/blockbook/build/tools
go env -w GO111MODULE=off
go run build/templates/generate.go $coin
go env -w GO111MODULE=auto

# backend
if ([ $package = "backend" ] || [ $package = "all" ]) && [ -d build/pkg-defs/backend ]; then
    (cd build/pkg-defs/backend && dpkg-buildpackage -b -us -uc $@)
fi

# blockbook
if ([ $package = "blockbook" ] || [ $package = "all" ]) && [ -d build/pkg-defs/blockbook ]; then
    export VERSION=$(cd build/pkg-defs/blockbook && dpkg-parsechangelog | sed -rne 's/^Version: ([0-9.]+)([-+~].+)?$/\1/p')

    # With BB_BINARY_CACHE set, a clean commit is compiled and unit-tested once and its binary reused.
    cached_binary=""
    if [ -n "$BB_BINARY_CACHE" ] && [ -n "$GITCOMMIT" ] && [[ "$GITCOMMIT" != *-dirty ]]; then
        cached_binary="$BB_BINARY_CACHE/blockbook-${VERSION}-${GITCOMMIT//[^A-Za-z0-9._-]/_}"
    fi

    cp ldb sst_dump build/pkg-defs/blockbook
    if [ -n "$cached_binary" ] && [ -f "$cached_binary" ]; then
        echo "Reusing cached Blockbook binary $cached_binary"
        # Without the Makefile debhelper has nothing to build or test.
        cp "$cached_binary" build/pkg-defs/blockbook/blockbook
        touch "$cached_binary"
        reused_binary=1
    else
        cp Makefile build/pkg-defs/blockbook
        reused_binary=0
    fi
    cp /src/openapi.yaml build/pkg-defs/blockbook
    cp -r /src/static build/pkg-defs/blockbook
    mkdir build/pkg-defs/blockbook/cert && cp /src/server/testcert.* build/pkg-defs/blockbook/cert
    (cd build/pkg-defs/blockbook && dpkg-buildpackage -b -us -uc $@)

    if [ -n "$cached_binary" ] && [ "$reused_binary" -eq 0 ]; then
        echo "Caching Blockbook binary as $cached_binary"
        cp build/pkg-defs/blockbook/blockbook "$cached_binary.tmp.$$"
        chown $PACKAGER "$cached_binary.tmp.$$"
        mv -f "$cached_binary.tmp.$$" "$cached_binary"
        find "$BB_BINARY_CACHE" -maxdepth 1 -type f -name 'blockbook-*' -mtime +7 -delete
    fi
fi

# copy packages
mv build/pkg-defs/*.deb /out
chown $PACKAGER /out/*.deb
