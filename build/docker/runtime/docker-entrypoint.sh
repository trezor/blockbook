#!/bin/bash
# Starts Blockbook for the coin in COIN with the config rendered into the image at build time.
#   no arguments        sync and serve, like the systemd unit of the Debian package
#   -flag ...           run blockbook with only the config, data dir and these flags (maintenance)
#   list-coins          print the supported coin aliases and their ports
#   any other command   run it as is (ldb, sst_dump, bash)
set -euo pipefail

coins_dir=/opt/blockbook/coins

if [[ "${1:-}" == "list-coins" ]]; then
    printf 'ALIAS\tNAME\tPUBLIC\tINTERNAL\n'
    cat "$coins_dir/coins.tsv"
    exit 0
fi
if [[ $# -gt 0 && "$1" != -* ]]; then
    exec "$@"
fi

if [[ -z "${COIN:-}" ]]; then
    echo "COIN is not set; run the image with 'list-coins' to see the supported aliases" >&2
    exit 64
fi
coin_dir="$coins_dir/$COIN"
if [[ ! -f "$coin_dir/blockchaincfg.json" ]]; then
    echo "unknown COIN '$COIN'; run the image with 'list-coins' to see the supported aliases" >&2
    exit 64
fi
if [[ -z "${BB_RPC_URL:-}" ]]; then
    echo "warning: BB_RPC_URL is not set, so Blockbook connects to the backend on 127.0.0.1 inside the container" >&2
fi

base=(-blockchaincfg="$coin_dir/blockchaincfg.json" -datadir=/data/db -logtostderr)
if [[ $# -gt 0 ]]; then
    exec blockbook "${base[@]}" "$@"
fi

mapfile -t coin_args < "$coin_dir/args"
# BB_EXTRA_ARGS goes last so its flags override the coin defaults; it is word-split on purpose.
# shellcheck disable=SC2206
extra_args=(${BB_EXTRA_ARGS:-})
exec blockbook "${base[@]}" -sync "${coin_args[@]}" "${extra_args[@]}"
