# syntax=docker/dockerfile:1
#
# Runtime image of Blockbook for self-hosters: one image for every coin, the coin is picked
# at runtime with COIN=<alias>. Build it from the repository root with `make docker-image`
# or `docker buildx bake` (docker-bake.hcl); see docs/docker.md.
#
# The builder stage is the regular build environment (build/docker/bin), so the binary is
# built exactly like the one in the Debian packages. RUNTIME_IMAGE must be the same OS
# release as the build environment's BASE_IMAGE, because the binary links against its glibc.

ARG RUNTIME_IMAGE=debian:13-slim

FROM blockbook-build AS builder
ARG VERSION=devel
ARG GITCOMMIT=unknown
COPY . /src
RUN mkdir -p /dist \
    && make build tools OUT=/dist PACKAGER=0:0 VERSION="${VERSION}" GITCOMMIT="${GITCOMMIT}" ARGS= \
    && cd /go/src/github.com/trezor/blockbook \
    && go run ./build/tools/dockerconfig /dist/coins \
    && cp -r static openapi.yaml /dist/
# Resolve the shared libraries the binaries need to their Debian packages, so the runtime stage
# installs exactly those instead of a hand-kept list that drifts from the build environment.
RUN for lib in $(ldd /dist/blockbook /dist/ldb /dist/sst_dump | awk '/=> \//{print $3}' | sort -u); do \
        dpkg -S "$lib" 2>/dev/null || dpkg -S "$(realpath "$lib")" 2>/dev/null || dpkg -S "/usr$lib"; \
    done | cut -d: -f1 | sort -u > /dist/runtime-packages \
    && cat /dist/runtime-packages

FROM ${RUNTIME_IMAGE}
ARG VERSION=devel
ARG GITCOMMIT=unknown
ARG DEBIAN_FRONTEND=noninteractive
COPY --from=builder /dist/runtime-packages /tmp/runtime-packages
RUN apt-get update \
    && xargs -a /tmp/runtime-packages apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* /tmp/runtime-packages \
    && groupadd --system --gid 10001 blockbook \
    && useradd --system --uid 10001 --gid blockbook --no-create-home --home-dir /data --shell /usr/sbin/nologin blockbook \
    && mkdir -p /data \
    && chown blockbook:blockbook /data

COPY --from=builder /dist/blockbook /dist/ldb /dist/sst_dump /opt/blockbook/bin/
COPY --from=builder /dist/static /opt/blockbook/static
COPY --from=builder /dist/openapi.yaml /opt/blockbook/openapi.yaml
COPY --from=builder /dist/coins /opt/blockbook/coins
COPY build/docker/runtime/docker-entrypoint.sh build/docker/runtime/healthcheck.sh /usr/local/bin/

# Same allocator tuning as the systemd unit, see docs/env.md.
ENV PATH=/opt/blockbook/bin:$PATH \
    MALLOC_CONF=narenas:8,background_thread:true

LABEL org.opencontainers.image.title="Blockbook" \
      org.opencontainers.image.description="Trezor Blockbook blockchain indexer; pick the coin with COIN=<alias>" \
      org.opencontainers.image.source="https://github.com/trezor/blockbook" \
      org.opencontainers.image.licenses="AGPL-3.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${GITCOMMIT}"

USER blockbook
WORKDIR /opt/blockbook
VOLUME /data
HEALTHCHECK --interval=30s --timeout=5s --start-period=2m CMD ["healthcheck.sh"]
ENTRYPOINT ["docker-entrypoint.sh"]
