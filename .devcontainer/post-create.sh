#!/usr/bin/env bash
# One-time setup of the Blockbook Dev Container, run by postCreateCommand before the firewall
# (postStartCommand) comes up and removes the setup sudo rule.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# updateRemoteUserUID can move the user to the host UID after the image was built, leaving GOPATH
# and the volumes with the image's owner; hand them to the current user.
sudo chown -R "$(id -u):$(id -g)" "${GOPATH:-/go}" "$(go env GOCACHE)" \
    "${CLAUDE_CONFIG_DIR:-$HOME/.claude}" /commandhistory

go mod download
npm ci --prefix tests/openapi --prefer-offline --no-audit --no-fund

contrib/system-check.sh

# Optional per-developer setup (shell, dotfiles, extra tools); the file is gitignored and runs last
# so it sees the finished environment. It still has sudo and unrestricted network.
if [[ -f .devcontainer/post-create.local.sh ]]; then
    bash .devcontainer/post-create.local.sh
fi
