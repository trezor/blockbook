#!/usr/bin/env bash
# One-time setup of the Blockbook Dev Container, run by postCreateCommand.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# The build environment image runs as root and pre-downloads the Go modules into GOPATH, and
# fresh named volumes are root-owned; hand them to the container user so it can write to them.
sudo chown -R "$(id -u):$(id -g)" "${GOPATH:-/go}" "$(go env GOCACHE)" "${CLAUDE_CONFIG_DIR:-$HOME/.claude}"

# Python tooling of contrib/scripts and .github/scripts (render_grafana.py needs PyYAML).
sudo apt-get update
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends python3 python3-yaml jq
sudo rm -rf /var/lib/apt/lists/*

go mod download
npm ci --prefix tests/openapi --prefer-offline --no-audit --no-fund

contrib/system-check.sh

# Optional per-developer setup (shell, dotfiles, extra tools); the file is gitignored and runs last
# so it sees the finished environment.
if [[ -f .devcontainer/post-create.local.sh ]]; then
    bash .devcontainer/post-create.local.sh
fi
