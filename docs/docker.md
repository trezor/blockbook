# Running Blockbook in Docker

`ghcr.io/trezor/blockbook` is a general Blockbook image. One image serves every
supported coin: you choose the coin with `COIN` and point Blockbook at a backend (full node)
that you run yourself. The image contains Blockbook only, not the backend.

Images are published for `linux/amd64` and `linux/arm64`:

| Tag | Built from |
|---|---|
| `0.6.0`, `0.6` | release tags `v0.6.0` |
| `stable` | the latest release tag (not pre-releases such as `v0.6.0-rc1`) |
| `edge` | the latest `master` |
| `sha-<commit>` | a specific commit |

## Quick start

List the coins and the ports each one uses:

```bash
docker run --rm ghcr.io/trezor/blockbook:edge list-coins
```

Run Blockbook for Bitcoin against a node at `10.0.0.5`:

```bash
docker run -d --name blockbook-bitcoin \
  -e COIN=bitcoin \
  -e BB_RPC_URL=http://10.0.0.5:8030 \
  -e BB_RPC_USER=rpc -e BB_RPC_PASS=rpc \
  -e BB_MQ_URL=tcp://10.0.0.5:38330 \
  -v blockbook-bitcoin:/data \
  -p 9130:9130 \
  --ulimit nofile=500000:500000 \
  --stop-timeout 300 \
  ghcr.io/trezor/blockbook:edge
```

Then open `http://localhost:9130/`. The public port (`9130` for Bitcoin) serves the API, the
websocket used by Trezor Suite and the explorer. The internal port (`9030` for Bitcoin) serves
`/admin`, sync status and Prometheus metrics; don't publish it to the internet.

## Configuration

| Variable | Meaning |
|---|---|
| `COIN` | Coin alias from `list-coins`. Required. |
| `BB_RPC_URL` | Backend JSON-RPC URL. Without it Blockbook connects to `127.0.0.1` inside the container, which only works with `--network host`. |
| `BB_RPC_URL_WS` | Backend websocket URL. Needed by EVM coins (Ethereum, BSC, Polygon, ...), which subscribe to new blocks over websocket. |
| `BB_RPC_USER`, `BB_RPC_PASS` | Backend RPC credentials, for bitcoind-like backends. |
| `BB_MQ_URL` | Backend ZeroMQ endpoint (for example `tcp://bitcoind:38330`), for bitcoind-like backends. |
| `BB_CONSENSUS_URL` | Ethereum only: the consensus client version endpoint (`http://<beacon node>/eth/v1/node/version`), shown on the status page. Optional. |
| `BB_EXTRA_ARGS` | Extra `blockbook` flags, appended after the coin defaults so they override them, for example `-workers=4 -dbcache=2147483648`. |

All variables in [env.md](env.md) also work, for example `BB_ADMIN_USER` / `BB_ADMIN_PASSWORD`
to enable `/admin` and `<coin>_WS_ALLOWED_ORIGINS` to restrict websocket origins.

The backend must be configured as Blockbook expects: for bitcoind-like coins `-txindex` plus the
ZeroMQ `zmqpubhashtx` and `zmqpubhashblock` notifications; for EVM coins the `eth`, `net`,
`web3`, `debug` and `txpool` APIs over HTTP and websocket. The backend command line used for the
official deployment of each coin is `backend.exec_command_template` in
[configs/coins](/configs/coins).

## Data and resources

- The index lives in `/data`. Keep it on a persistent volume on a fast SSD; losing it means a full
  resync. The container runs as UID/GID `10001`, so a bind-mounted directory must be writable by
  it: `chown -R 10001:10001 /srv/blockbook`.
- Give the container time to stop. Blockbook closes RocksDB on `SIGTERM`, which can take minutes
  under load; Docker's default 10 seconds risks a corrupted index. Use `--stop-timeout 300`
  (`stop_grace_period: 5m` in compose).
- Raise the open-files limit (`--ulimit nofile=500000:500000`). RocksDB and every websocket client
  hold a file descriptor.
- The [README](/README.md) lists the memory and disk the initial sync needs.
- TLS is not configured in the image. Put Blockbook behind a reverse proxy that terminates TLS.

## Docker Compose with a backend

Bitcoin Core and Blockbook on one host. Use a Bitcoin Core image you trust, and change the RPC
password:

```yaml
services:
  bitcoind:
    image: <bitcoin core image>
    command:
      - -server
      - -txindex
      - -rpcbind=0.0.0.0
      - -rpcallowip=0.0.0.0/0
      - -rpcport=8030
      - -rpcuser=rpc
      - -rpcpassword=change-me
      - -zmqpubhashtx=tcp://0.0.0.0:38330
      - -zmqpubhashblock=tcp://0.0.0.0:38330
    volumes:
      - bitcoind:/home/bitcoin/.bitcoin
    stop_grace_period: 5m

  blockbook:
    image: ghcr.io/trezor/blockbook:edge
    environment:
      COIN: bitcoin
      BB_RPC_URL: http://bitcoind:8030
      BB_RPC_USER: rpc
      BB_RPC_PASS: change-me
      BB_MQ_URL: tcp://bitcoind:38330
    volumes:
      - blockbook:/data
    ports:
      - "9130:9130"
    ulimits:
      nofile: 500000
    stop_grace_period: 5m
    depends_on:
      - bitcoind

volumes:
  bitcoind:
  blockbook:
```

Don't publish the backend RPC port; inside the compose network only Blockbook can reach it.

## Maintenance commands

Arguments that start with `-` replace the default sync-and-serve flags, so the same image runs
Blockbook's one-off modes against the same volume. Stop the running container first.

```bash
docker run --rm -e COIN=bitcoin -v blockbook-bitcoin:/data ghcr.io/trezor/blockbook:edge -repair
docker run --rm -e COIN=bitcoin -v blockbook-bitcoin:/data ghcr.io/trezor/blockbook:edge -fixutxo
```

Any other command runs as is, for example the RocksDB tools:

```bash
docker run --rm -v blockbook-bitcoin:/data ghcr.io/trezor/blockbook:edge ldb --db=/data/db list_column_families
```

## Building the image

```bash
make docker-image   # builds blockbook:local for this machine
```

The build is defined in [docker-bake.hcl](/docker-bake.hcl) and
[build/docker/runtime](/build/docker/runtime). It compiles Blockbook in the same build
environment as the Debian packages and renders the configs of all coins with
`go run ./build/tools/dockerconfig`. CI (`.github/workflows/docker.yml`) builds and publishes the
image for `master` and release tags.
