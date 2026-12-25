# initialize from the image defined by BASE_IMAGE
ARG BASE_IMAGE
FROM $BASE_IMAGE
ARG DEBIAN_FRONTEND=noninteractive
ARG PORTABLE_ROCKSDB

RUN apt-get update && \
    apt-get upgrade -y && \
    apt-get install -y build-essential git wget pkg-config lxc-dev libzmq3-dev \
                       libgflags-dev libsnappy-dev zlib1g-dev libbz2-dev \
                       libzstd-dev liblz4-dev graphviz && \
    apt-get clean
ARG GOLANG_VERSION
ENV GOLANG_VERSION=go1.26.11
ENV ROCKSDB_VERSION=v9.10.0
ENV GOPATH=/go
ENV PATH=$PATH:$GOPATH/bin
ENV CGO_CFLAGS="-I/opt/rocksdb/include"
ENV CGO_LDFLAGS="-L/opt/rocksdb -ldl -lrocksdb -lstdc++ -lm -lz -lbz2 -lsnappy -llz4 -lzstd"
ARG TCMALLOC

# The Blockbook binary links jemalloc statically (JEMALLOC=0 keeps glibc malloc); see docs/build.md.
ARG JEMALLOC=1
ENV JEMALLOC=${JEMALLOC}
RUN if [ "${JEMALLOC}" != "0" ]; then apt-get install -y libjemalloc-dev; fi

RUN mkdir /build

RUN if [ -n "${TCMALLOC}" ]; then \
    echo "Using TCMALLOC"; \
    apt-get install -y google-perftools; \
    ln -s /usr/lib/libtcmalloc.so.4 /usr/lib/libtcmalloc.so;\
fi

# install and configure go
ARG TARGETPLATFORM
RUN if [ "$TARGETPLATFORM" = "linux/amd64" ]; then ARCHITECTURE=amd64; GO_SHA256=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec; \
    elif [ "$TARGETPLATFORM" = "linux/arm64" ]; then ARCHITECTURE=arm64; GO_SHA256=6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e; \
    elif [ "$TARGETPLATFORM" = "linux/aarch64" ]; then ARCHITECTURE=arm64; GO_SHA256=6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e; \
    else ARCHITECTURE=amd64; GO_SHA256=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec; fi \
    && cd /opt && wget https://dl.google.com/go/$GOLANG_VERSION.linux-$ARCHITECTURE.tar.gz \
    && echo "$GO_SHA256  $GOLANG_VERSION.linux-$ARCHITECTURE.tar.gz" | sha256sum -c - \
    && tar xf $GOLANG_VERSION.linux-$ARCHITECTURE.tar.gz
RUN ln -s /opt/go/bin/go /usr/bin/go
RUN mkdir -p $GOPATH
RUN echo -n "GO version: " && go version
RUN echo -n "GOPATH: " && echo $GOPATH

# install rocksdb
# Clone, build and prune happen in one layer so the ~5.5 GB source and object tree never reaches the image;
# only the headers and the static library (debug info stripped) stay in /opt/rocksdb for CGO_* above.
# RocksDB must not detect jemalloc: it would link ldb and sst_dump against libjemalloc.so and the package
# would stop installing with a bare dpkg -i. The Blockbook binary links the static archive instead.
RUN git clone -b $ROCKSDB_VERSION --depth 1 https://github.com/facebook/rocksdb.git /tmp/rocksdb \
    && test "$(git -C /tmp/rocksdb rev-parse HEAD)" = "ae8fb3e5000e46d8d4c9dbf3a36019c0aaceebff" \
    && cd /tmp/rocksdb \
    && ROCKSDB_DISABLE_JEMALLOC=1 CFLAGS=-fPIC CXXFLAGS=-fPIC PORTABLE=$PORTABLE_ROCKSDB DISABLE_WARNING_AS_ERROR=1 make -j 4 release \
    && strip ldb sst_dump && cp ldb sst_dump /build \
    && mkdir -p /opt/rocksdb && cp -r include librocksdb.a /opt/rocksdb/ \
    && strip --strip-debug /opt/rocksdb/librocksdb.a \
    && cd / && rm -rf /tmp/rocksdb

# pre-load depencencies
RUN \
    cleanup() { rm -rf $GOPATH/src/github.com/trezor ; } && \
    trap cleanup EXIT && \
    mkdir -p $GOPATH/src/github.com/trezor && \
    cd $GOPATH/src/github.com/trezor && \
    git clone https://github.com/trezor/blockbook.git && \
    cd blockbook && \
    go mod download

ADD Makefile /build/Makefile

VOLUME /out

WORKDIR /build
