# Hivemind Testnet Setup Guide

This guide walks through building, configuring, and running a Hivemind PoUW testnet — from a single local node to a multi-node network with GPU miners.

## Prerequisites

- **Go 1.21+** — for building the node and CLI
- **Rust 1.75+** — for building the PoUW miner
- **LibTorch 2.x** — PyTorch C++ backend required by the miner ([install guide](https://github.com/LaurentMazare/tch-rs/blob/main/README.md))
- **IPFS daemon** (optional) — for distributed content storage; a local file-based store is used as fallback

## 1. Build

### Go Node

```bash
cd /path/to/hivemindv1
go build -o hivemind .
```

### CLI Tool

```bash
go build -o dilithium-cli ./cmd/dilithium-cli
```

### Rust PoUW Miner

The miner depends on LibTorch. Set the `LIBTORCH` environment variable before building:

```bash
# macOS (PyTorch pip install)
export LIBTORCH_USE_PYTORCH=1

# — OR — point to a standalone LibTorch download
export LIBTORCH=/path/to/libtorch

# Linux: also set LD_LIBRARY_PATH
export LD_LIBRARY_PATH=${LIBTORCH}/lib:$LD_LIBRARY_PATH

# macOS: also set DYLD_LIBRARY_PATH
export DYLD_LIBRARY_PATH=${LIBTORCH}/lib:$DYLD_LIBRARY_PATH

cd cmd/hivemind-miner
cargo build --release
```

The binary is at `cmd/hivemind-miner/target/release/hivemind-miner`.

To build with CUDA GPU support:

```bash
cargo build --release --features cuda
```

## 2. Create a Wallet

Generate a wallet address to receive mining rewards:

```bash
./dilithium-cli init
./dilithium-cli address
```

This creates a Dilithium (post-quantum) keypair under `~/.dilithium/wallet/` and prints your address. Copy the address — you'll need it for the miner.

## 3. Single-Node Testnet

### Start the Node

```bash
./hivemind \
  --port 1701 \
  --api-port 8001 \
  --api-addr 0.0.0.0 \
  --no-seeds \
  --data-dir ./testnet-data
```

| Flag | Purpose |
|------|---------|
| `--port` | P2P listen port (default: 1701) |
| `--api-port` | HTTP API port (default: 8001) |
| `--api-addr` | API bind address (`0.0.0.0` exposes to network, `127.0.0.1` is local only) |
| `--no-seeds` | Don't connect to mainnet seed nodes |
| `--data-dir` | Isolated data directory for testnet |

On first start, the node will:
1. Create the genesis block (hardcoded, deterministic)
2. Initialize the content store (local file-based under `testnet-data/contentstore/`)
3. Create the **genesis training task** — uploads initial weight descriptors and model config to the content store, then creates a training task for `hivemind-gpt-small-v1`

You should see output like:

```
Genesis training task created: <task-id> (model: hivemind-gpt-small-v1, weights: hive-...)
PoUW consensus: ACTIVE (fork height: 0, current: 0)
API listening on 0.0.0.0:8001
```

### Verify the Node

```bash
# Node status
curl http://localhost:8001/status | jq .

# Training task is active
curl http://localhost:8001/training/status | jq .

# Should show has_active_task: true
curl http://localhost:8001/training/task | jq .
```

### Start the Miner

In a separate terminal:

```bash
./cmd/hivemind-miner/target/release/hivemind-miner \
  --node-url http://127.0.0.1:8001 \
  --address <YOUR_WALLET_ADDRESS> \
  --verbose
```

| Flag | Purpose |
|------|---------|
| `--node-url` / `-n` | Node API URL (default: `http://127.0.0.1:8001`) |
| `--address` / `-a` | Your wallet address for block rewards (**required**) |
| `--gpu-device` / `-g` | GPU device index; `-1` for CPU only (default: 0) |
| `--threads` / `-t` | Training threads; `0` = auto-detect (default: 0) |
| `--verbose` / `-v` | Enable debug logging |
| `--weights-dir` | Weights cache directory (default: `~/.hivemind/weights`) |

The miner will:
1. Connect to the node and check status
2. Request a training assignment (`POST /training/assign`)
3. Download model weights and training batch from the content store
4. Run forward/backward passes to compute gradients
5. Build a Merkle tree of gradients and find a nonce where the gradient commitment hash meets 8-bit difficulty
6. Upload updated weights to the content store
7. Submit the block via `POST /block/submit-pouw`
8. Repeat

### Monitor Training Progress

```bash
# Loss curve (entries accumulate as blocks are mined)
curl http://localhost:8001/training/loss-curve | jq .

# Latest model state
curl http://localhost:8001/model/state | jq .

# Blockchain height
curl http://localhost:8001/stats | jq '.data.blockchain.height'
```

## 4. Multi-Node Testnet

### Node 1 (Bootstrap Node)

```bash
./hivemind \
  --port 1701 \
  --api-port 8001 \
  --api-addr 0.0.0.0 \
  --no-seeds \
  --data-dir ./testnet-node1
```

### Node 2

```bash
./hivemind \
  --port 1702 \
  --api-port 8002 \
  --api-addr 0.0.0.0 \
  --no-seeds \
  --connect 127.0.0.1:1701 \
  --data-dir ./testnet-node2
```

### Node 3

```bash
./hivemind \
  --port 1703 \
  --api-port 8003 \
  --api-addr 0.0.0.0 \
  --no-seeds \
  --connect 127.0.0.1:1701 \
  --data-dir ./testnet-node3
```

Each additional node uses `--connect` to point to the bootstrap node. The P2P layer handles peer discovery from there.

### Run Miners Against Different Nodes

```bash
# Miner 1 → Node 1
hivemind-miner -n http://127.0.0.1:8001 -a <ADDR1>

# Miner 2 → Node 2
hivemind-miner -n http://127.0.0.1:8002 -a <ADDR2>
```

Blocks mined on any node are broadcast to peers and the chain stays in sync.

## 5. Environment Variables

All node flags can alternatively be set via environment variables:

| Variable | Equivalent Flag |
|----------|----------------|
| `HIVEMIND_P2P_PORT` | `--port` |
| `HIVEMIND_API_PORT` | `--api-port` |
| `HIVEMIND_DATA_DIR` | `--data-dir` |
| `HIVEMIND_MINER` | `--miner` |
| `HIVEMIND_AUTO_MINE` | `--auto-mine` (set to `true`) |
| `HIVEMIND_IPFS_URL` | N/A — IPFS daemon URL (e.g. `localhost:5001`) |

## 6. Using IPFS (Optional)

By default, content (model weights, training batches) is stored locally on disk. For multi-node setups where miners need to share weights, you can run an IPFS daemon:

```bash
# Install and start IPFS
ipfs init
ipfs daemon &

# Tell the node to use it
export HIVEMIND_IPFS_URL=localhost:5001
./hivemind --no-seeds --data-dir ./testnet-data
```

The node will log `Content store: IPFS (localhost:5001)` on startup if connected. If IPFS is unavailable, it falls back to the local file store automatically.

## 7. Verification Checklist

After starting the node and miner, verify each step:

| Check | Command | Expected |
|-------|---------|----------|
| Node is running | `curl localhost:8001/status` | `success: true` |
| Training task exists | `curl localhost:8001/training/status` | `has_active_task: true` |
| Task has weights CID | `curl localhost:8001/training/task` | `latest_weights_cid` is non-empty |
| Miner gets assignments | Miner log | `Received assignment: model=hivemind-gpt-small-v1 ...` |
| Blocks are being mined | `curl localhost:8001/stats \| jq .data.blockchain.height` | Height increases |
| Loss curve has entries | `curl localhost:8001/training/loss-curve` | Array with entries |
| Peers connected (multi-node) | `curl localhost:8001/peers` | `count > 0` |

## 8. Troubleshooting

**Node: "No active training task"**
The genesis task should be created automatically on first start. Check that `--data-dir` points to a writable directory. Look for `Genesis training task created` in the node output.

**Miner: "No training assignment available"**
The miner retries every 5 seconds. Ensure the node is running and the training task is active. Check `curl localhost:8001/training/status`.

**Miner: LibTorch not found**
Set `LIBTORCH` to your LibTorch installation directory, or set `LIBTORCH_USE_PYTORCH=1` if you have PyTorch installed via pip. On macOS, also set `DYLD_LIBRARY_PATH`. On Linux, set `LD_LIBRARY_PATH`.

**Miner: Block submission failed**
Check the node logs for the specific rejection reason. Common causes:
- Gradient commitment hash doesn't meet 8-bit difficulty (miner needs to find a valid nonce)
- Block hash doesn't meet 8-bit minimum difficulty
- Loss increased too much (anti-poisoning check: max +0.05 increase)

**Multi-node: Peers not connecting**
Ensure `--api-addr 0.0.0.0` is set and firewall allows the P2P port. Verify with `curl localhost:8001/peers`.

**Resetting testnet data**
To start fresh, delete the data directory:

```bash
rm -rf ./testnet-data
```

The node will recreate the genesis block and training task on next start.

## 9. Key API Endpoints Reference

| Endpoint | Method | Purpose |
|----------|--------|---------|
| `/status` | GET | Node status, height, peers |
| `/stats` | GET | Explorer stats (height, hashrate, supply) |
| `/training/status` | GET | Training task status |
| `/training/task` | GET | Active training task details |
| `/training/assign?miner=ADDR` | POST | Get next batch assignment |
| `/training/loss-curve` | GET | Training loss history |
| `/model/state` | GET | Latest model weights CID, loss |
| `/model/weights?cid=CID` | GET | Download model weights |
| `/block/submit-pouw` | POST | Submit PoUW block (used by miner) |
| `/content/put` | POST | Upload content to store |
| `/content/get?cid=CID` | GET | Download content by CID |
| `/chain?limit=N&page=P` | GET | Browse blockchain |
| `/peers` | GET | Connected peers |
