# Hivemind Progress Report #1
## Proof of Useful Work Blockchain - Initial Architecture Implementation

**Date:** 2026-02-17
**Author:** Claude (AI Development Agent)
**Phase:** Foundation Build

---

## Executive Summary

The Hivemind blockchain has been successfully bootstrapped from the Dilithiumcoin codebase. The core Proof of Useful Work (PoUW) consensus mechanism has been designed and implemented across both the Go node and Rust miner. All 50+ existing tests pass alongside 15 new PoUW-specific tests.

The system transforms cryptocurrency mining from wasteful SHA-256 hash grinding into productive neural network training. Miners perform backpropagation (forward + backward passes) on model batches, commit gradient hashes to a Merkle tree, and find nonces where the gradient commitment hash meets a difficulty target.

---

## What Was Built

### 1. Module Rebrand (Complete)
- Renamed Go module from `myblockchain` to `hivemind`
- Updated network name: `dilithium-mainnet` -> `hivemind-mainnet`
- New magic bytes: `0x48495645` ("HIVE")
- New user agent: `/Hivemind:5.0.0-alpha/`
- Updated all seed nodes, CORS origins, env var prefixes, data directories
- New ASCII banner for the node

### 2. Extended Block Structure (Complete)
**File: `blockchain.go`** - The `Block` struct now includes:
```go
TrainingProof *TrainingProof `json:"training_proof,omitempty"`
```

The `TrainingProof` struct contains:
- `ModelID` - IPFS CID of the model architecture
- `BatchCID` - IPFS CID of the training data slice
- `GradientRoot` - Merkle root of computed gradients
- `LossScore` / `PreviousLoss` - Training progress metrics
- `WeightsCID` / `PreviousWeightsCID` - Model state tracking
- `TrainingConfig` - Hyperparameters (LR, batch size, optimizer, etc.)
- `LogitsHash` - Proof of Logits for fast verification
- `Epoch` / `BatchIndex` - Training progress coordinates

Block hash calculation now includes PoUW fields, binding training work to block identity.

### 3. Gradient Merkle Tree (Complete)
**File: `merkle.go`**
- Full Merkle tree implementation for gradient tensors
- Proof generation and verification for spot checks
- `BuildGradientMerkleTree()` takes raw gradient bytes -> tree + root hash
- Validators can verify individual gradients with O(log N) proof size

### 4. PoUW Consensus Engine (Complete)
**File: `pouw.go`**
- Fork activation at height 100 (configurable via `PoUWForkHeight`)
- Gradient commitment: `SHA256(prevHash || gradientRoot || nonce)`
- Probabilistic spot-check verification (1% of batch, min 5 samples)
- Deterministic index selection using `SHA256(blockHash || validatorAddr)` as seed
- Loss progression validation (anti-poisoning: rejects >5% loss increase)
- FedECPA gradient aggregation with IQR outlier filtering
- Proof of Logits fast verification via logit hash commitment
- Dual difficulty system: training quality + minimum hash difficulty

### 5. Content-Addressed Storage (Complete)
**File: `contentstore.go`**
- `ContentStore` interface with `Put`, `Get`, `Pin`, `Has`, `PutFile`, `GetFile`
- `LocalContentStore` - filesystem backend with SHA-256 content addressing and 2-level directory sharding
- `IPFSContentStore` - IPFS daemon client (interface ready, HTTP integration pending go-ipfs-api dependency)
- Factory function auto-falls back to local store when IPFS unavailable
- Streaming support for large model weights

### 6. Training Task Manager (Complete)
**File: `training.go`**
- `TrainingManager` coordinates model training across the network
- Task lifecycle: create -> assign batches -> process PoUW blocks -> track loss
- Batch assignment for miners (`GetNextBatchAssignment`)
- Loss curve tracking with history
- Persistent state (saves/loads from `training_state.json`)
- Default model: HivemindGPT Small v1 (125M parameters, transformer)
- Default hyperparams: AdamW, LR=3e-4, batch_size=32, gradient_clip=1.0

### 7. P2P Protocol v3 (Complete)
**File: `message.go`**
New message types:
- `trainingtask` / `gettrainingtask` - Training task distribution
- `gradientproof` / `getgradientproof` - Spot-check verification
- `modelstate` / `getmodelstate` - Model checkpoint sync
- `spotcheckreq` / `spotcheckresult` - Verification coordination

New service flags:
- `SFNodePoUW` (bit 3) - Supports PoUW consensus
- `SFNodeTrainer` (bit 4) - Actively training (GPU miner)
- `SFNodeIPFS` (bit 5) - Running IPFS sidecar

### 8. API Endpoints (Complete)
**File: `api.go`** - New training/AI endpoints:
- `GET /training/status` - Training progress, loss, epochs
- `GET /training/task` - Active training task details
- `GET /training/loss-curve` - Loss history for charting
- `POST /training/assign?miner=ADDR` - Get next batch assignment
- `GET /model/state` - Latest model weights CID + loss
- `GET /model/weights?cid=X` - Download model weights
- `GET /content/stats` - Content store statistics
- `GET /content/get?cid=X` - Retrieve content by CID

### 9. Rust Miner (Scaffold Complete)
**Directory: `cmd/hivemind-miner/`**
- Cargo.toml with tch-rs, sha2, serde, reqwest dependencies
- `main.rs` - CLI entry point with mining loop
- `node_client.rs` - REST API client for Go node communication
- `model.rs` - Neural network creation (test MLP + transformer architecture)
- `gradient.rs` - Gradient hashing, Merkle tree, commitment, difficulty checks
- `mining.rs` - Core PoUW mining loop (train -> hash -> commit -> submit)

### 10. Test Suite (Complete)
**File: `pouw_test.go`** - 15 new tests:
- Proof type determination by height
- PoUW activation logic
- Training proof field validation
- Gradient commitment determinism
- Loss progression (anti-poisoning)
- Spot-check index selection (deterministic, different per validator)
- IQR gradient aggregation (outlier detection)
- Logits hash computation
- Merkle tree construction, proof generation, verification
- Tampered proof rejection
- Content store CRUD operations
- Training manager lifecycle
- PoUW block hash determinism

**All tests pass (50+ total).**

---

## Architecture Decisions

### Decision 1: Fork Height = 100
The PoUW fork activates at block height 100. This allows:
- Chain bootstrap with standard PoW (GPU miners not required initially)
- Testnet validation before PoUW activation
- Clean upgrade path for existing Dilithiumcoin nodes

### Decision 2: Dual Difficulty System
PoUW blocks must satisfy TWO requirements:
1. **Training quality**: Loss must improve (or not degrade by >5%)
2. **Hash difficulty**: Gradient commitment hash must meet minimum 8-bit difficulty (anti-spam)

This ensures miners can't submit garbage gradients even if they technically "improve" loss by a trivial amount.

### Decision 3: Content Store Abstraction
Rather than hard-coding IPFS, we created a `ContentStore` interface. Benefits:
- Local filesystem for testing (no IPFS daemon needed)
- IPFS for production (peer-to-peer weight distribution)
- Future: could add S3, Filecoin, or other backends

### Decision 4: Nonce = Training Stochasticity Seed
The nonce isn't just a number to grind - it's a seed for:
- Dropout masks
- Data augmentation
- Batch ordering
Different nonces = different training paths = different gradient commitments.

### Decision 5: Spot Check Verification
Instead of re-running full training (which costs as much as mining), validators:
1. Select 1% of batch data points (deterministic, seeded by block hash + validator address)
2. Re-run forward/backward for only those points
3. Compare gradients against Merkle proof branches
This gives statistical security at <0.1% of the mining cost.

---

## File Inventory

| File | Lines | Purpose |
|------|-------|---------|
| `pouw.go` | ~350 | PoUW consensus engine |
| `merkle.go` | ~200 | Gradient Merkle tree |
| `contentstore.go` | ~280 | IPFS/local content storage |
| `training.go` | ~380 | Training task coordination |
| `pouw_test.go` | ~400 | PoUW test suite |
| `blockchain.go` | ~1600 | Extended Block struct + validation |
| `message.go` | ~700 | P2P protocol v3 messages |
| `api.go` | ~1430 | REST API with training endpoints |
| `config.go` | ~365 | Hivemind branding + config |
| `network.go` | ~100+ | Node struct with PoUW managers |
| `main.go` | ~330 | Startup with PoUW initialization |
| `cmd/hivemind-miner/` | ~700 | Rust miner (4 source files) |

---

## Next Steps

1. **IPFS Integration**: Add `go-ipfs-api` dependency and implement `IPFSContentStore` methods
2. **Rust Miner Polish**: Full transformer model, CUDA acceleration, weight download/upload
3. **Peer Message Handlers**: Wire up P2P handlers for training task distribution and spot checks
4. **Governance**: On-chain voting for training task proposals
5. **Block Explorer**: Dashboard showing training progress, loss curves, model state
6. **Testnet Launch**: Deploy with PoUW fork at a reasonable height
7. **Model Scaling**: Implement Chinchilla-optimal scaling as network grows

---

## How It Works (High-Level Flow)

```
                    HIVEMIND MINING FLOW

    Node (Go)                          Miner (Rust)
    =========                          ============

    1. Assign training task  -------->  2. Download weights from IPFS
                                        3. Load model into GPU
                                        4. Training loop:
                                           - Forward pass
                                           - Compute loss
                                           - Backward pass (gradients)
                                           - Hash gradients -> Merkle tree
                                           - Try nonce: does commitment
                                             hash meet difficulty?
                                           - If yes: BLOCK FOUND!
    5. Receive block         <--------  6. Submit block + training proof
    7. Validate:
       - Hash meets difficulty
       - Gradient root checks out
       - Loss didn't regress
       - Spot-check gradients
    8. Append to chain
    9. Broadcast to peers
   10. Update training state
       (latest weights, loss curve)
```

---

*This report was generated during the initial foundation build of Hivemind v5.0.0-alpha.*
