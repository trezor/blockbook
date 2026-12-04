// Builds the Blockbook runtime image (build/docker/runtime/Dockerfile) together with the build
// environment it compiles in, so a local build and the CI build are the same.
//
//   docker buildx bake --load              # local image blockbook:local for this machine
//   VERSION=0.6.0 docker buildx bake image # what .github/workflows/docker.yml runs per platform

// The build environment and the runtime image must use the same Debian release (glibc).
variable "DEBIAN_RELEASE" {
  default = "13"
}

variable "VERSION" {
  default = "devel"
}

variable "GITCOMMIT" {
  default = "unknown"
}

target "build-env" {
  context = "build/docker/bin"
  args = {
    BASE_IMAGE = "debian:${DEBIAN_RELEASE}"
    // A published image runs on CPUs other than the build machine's, so RocksDB must not be
    // compiled for the host CPU (the Makefile default PORTABLE=0 does that).
    PORTABLE_ROCKSDB = "1"
    JEMALLOC         = "1"
  }
}

// Filled in by docker/metadata-action in CI with the registry tags and OCI labels.
target "docker-metadata-action" {}

target "image" {
  inherits   = ["docker-metadata-action"]
  context    = "."
  dockerfile = "build/docker/runtime/Dockerfile"
  contexts = {
    blockbook-build = "target:build-env"
  }
  args = {
    RUNTIME_IMAGE = "debian:${DEBIAN_RELEASE}-slim"
    VERSION       = VERSION
    GITCOMMIT     = GITCOMMIT
  }
}

target "local" {
  inherits = ["image"]
  tags     = ["blockbook:local"]
}

group "default" {
  targets = ["local"]
}
