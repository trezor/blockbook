#!/bin/bash
# Healthy once the internal HTTP server of the coin in COIN accepts connections.
set -euo pipefail
port=$(awk -F'\t' -v coin="${COIN:-}" '$1 == coin {print $4}' /opt/blockbook/coins/coins.tsv)
[[ -n "$port" ]] || exit 1
exec 3<>"/dev/tcp/127.0.0.1/$port"
