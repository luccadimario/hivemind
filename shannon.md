# Dilithium Coin Security Audit Report

**Date:** 2026-02-12
**Auditor:** Shannon (via automated code review)
**Repository:** https://github.com/luccadimario/dilithiumcoin
**Scope:** Full codebase — API, blockchain, P2P networking, wallet, CLI, miner

---

## CRITICAL

### 1. API has ZERO authentication/authorization
**File:** `api.go:18-30`

Every endpoint is wide open: `/mine`, `/block/submit`, `/peers/ban`, `/peers/add`, `/transaction` — all accessible to anyone. The API binds to `0.0.0.0` (all network interfaces) by default, making it reachable from any machine on the network.

**Impact:** Anyone who can reach the port can mine to their own address, ban all peers, inject transactions, or DoS the node.

**Fix:** Add API key authentication or bind to `127.0.0.1` by default. Sensitive endpoints (`/mine`, `/peers/ban`, `/block/submit`) should require auth.

---

### 2. Wildcard CORS (`Access-Control-Allow-Origin: *`)
**File:** `api.go:35`

Combined with #1, **any website** a node operator visits can silently call the node API via JavaScript (CSRF via CORS). A malicious website could mine blocks to the attacker's address, ban all peers, or drain funds.

**Fix:** Remove wildcard CORS, or restrict to specific origins. At minimum, require a CSRF token on state-changing endpoints.

---

### 3. No HTTP request body size limits
**File:** `api.go:283, 456`

`json.NewDecoder(r.Body).Decode(&block)` reads the entire body with no size cap. An attacker can send a multi-GB JSON payload to cause OOM (memory exhaustion).

**Fix:** Wrap `r.Body` with `http.MaxBytesReader(w, r.Body, maxSize)` before decoding.

---

### 4. No TLS
**File:** `api.go:27`

API is plaintext HTTP only. Transaction data and node control commands traverse the network unencrypted.

**Fix:** Support `ListenAndServeTLS` or recommend reverse proxy (nginx/caddy) with TLS termination.

---

## HIGH

### 5. `/chain` returns entire blockchain — no pagination
**File:** `api.go:213-229`

`handleGetChain` serializes and sends ALL blocks in one response. As the chain grows, this becomes a memory bomb. Both the server (serialization) and client (receiving) allocate unbounded memory.

**Fix:** Add pagination (`?page=N&limit=M`) and cap responses.

---

### 6. No rate limiting on any endpoint

Mining, transaction submission, peer management — all can be spammed without limit.

- `/mine` triggers CPU-intensive proof-of-work. An attacker can spam this endpoint to exhaust CPU.
- `/transaction` can flood the mempool.
- `/peers/add` can force connections to arbitrary hosts (SSRF-like behavior).

**Fix:** Implement per-IP rate limiting middleware.

---

### 7. Chain replacement uses length only, not cumulative work
**File:** `network.go:306`

```go
if len(chain) > len(n.Blockchain.Blocks) && n.isValidChain(chain) {
```

Only checks chain length, not cumulative difficulty/proof-of-work. An attacker can create a longer chain with minimum difficulty (4) blocks, which is far cheaper than legitimate high-difficulty blocks, and force all nodes to accept it.

**Fix:** Compare cumulative difficulty (sum of `2^difficulty` for each block) instead of length.

---

### 8. P2P block difficulty not validated against chain rules
**File:** `network.go:249-258`

When receiving a block via P2P, the code verifies the block meets its *self-declared* difficulty, but doesn't check if that difficulty matches what the chain rules mandate. A malicious peer can submit a block with `Difficulty: 4` (minimum) when the chain requires `Difficulty: 8`.

**Fix:** Calculate expected difficulty from chain state and reject blocks that don't match.

---

### 9. No P2P message rate limiting
**File:** `peer.go:191-227`

A malicious peer can send unlimited messages with no throttling or scoring. 10MB max buffer per message (`peer.go:196`) allows memory pressure from many concurrent connections.

**Fix:** Track message rate per peer; ban peers exceeding thresholds.

---

### 10. Race condition in `/block/submit`
**File:** `api.go:276-360`

Difficulty is checked at line 295 *before* acquiring the mutex at line 314. Between those two points, another block could be added, changing the expected difficulty.

**Fix:** Move all validation inside the mutex, or re-check difficulty after acquiring the lock.

---

### 11. Transaction replay across chains
**File:** `transaction.go:82`

Signed data format: `fmt.Sprintf("%s%s%d%d", From, To, Amount, Timestamp)` contains no chain/network identifier. A transaction signed on mainnet can be replayed on testnet (and vice versa).

**Fix:** Include a chain ID in the signed data (e.g., `"dilithium-mainnet"`).

---

## MEDIUM

### 12. No block timestamp validation
**Files:** `blockchain.go`, `network.go`

Blocks can have any timestamp — far in the past or future. This corrupts difficulty adjustment calculations (which depend on timestamps).

**Fix:** Reject blocks with timestamps more than 2 hours in the future or before the previous block.

---

### 13. No max block size / max transactions per block enforcement
**File:** `blockchain.go`

`config.go` defines `MaxBlockSize: 1MB` and `MaxTxPerBlock: 5000`, but these limits are **never checked** during block validation. An attacker can submit blocks with millions of transactions.

**Fix:** Enforce these limits in `ValidateBlockTransactions`.

---

### 14. `math/rand` for security-sensitive nonces
**File:** `peer.go:283, 380`

`rand.Uint64()` is used for ping nonces and the peer manager nonce (self-connection detection). These are predictable (seeded by default). An attacker could predict the self-connection nonce and bypass the detection.

**Fix:** Use `crypto/rand` for all nonces.

---

### 15. `fmt.Sscanf` without error checking
**Files:** `api.go:242`, `main.go:277`

`fmt.Sscanf(indexStr, "%d", &index)` silently ignores parse errors, defaulting to 0. Invalid input like `?index=abc` silently returns block 0 instead of an error.

**Fix:** Use `strconv.ParseInt` with proper error handling.

---

### 16. Private key stored unencrypted
**File:** `cmd/dilithium-cli/wallet.go:60`

Private keys are PEM files with no passphrase encryption. Any process or user with filesystem read access can steal all funds.

**Fix:** Encrypt private keys with a user passphrase (e.g., AES-GCM).

---

### 17. `wallet export` prints private key to stdout
**File:** `cmd/dilithium-cli/wallet.go:155-176`

Raw private key written to terminal. Could be captured in logs, scrollback, screen recordings.

**Fix:** Add a confirmation prompt and warn about risks. Consider writing to a file instead.

---

### 18. No HTTP server timeouts
**File:** `api.go:27`

`http.ListenAndServe` uses Go's default (no timeout), enabling Slowloris attacks. `config.go` defines `ReadTimeout` and `WriteTimeout` but they are **never applied**.

**Fix:** Use `http.Server{ReadTimeout: ..., WriteTimeout: ...}` instead of the convenience function.

---

### 19. Explorer endpoints scan entire blockchain per request
**Files:** `api.go:846, 995`

`handleExplorerStats` and `handleGetAddress` load all blocks into memory and iterate through them for every single request.

**Fix:** Maintain a UTXO index or balance cache.

---

### 20. Peers.dat written world-readable
**File:** `peer.go:1499`

`os.WriteFile(path, data, 0644)` — any user on the system can read peer data.

**Fix:** Use `0600` permissions.

---

## LOW

### 21. Version mismatch across files

- `config.go:16`: `Version = "3.0.1"`, `VersionPatch = 3` (should be 1)
- `build.sh:7`: `VERSION="2.1.0"`

Not a security issue but indicates stale build config.

---

### 22. `Transaction.IsValid()` is misleading
**File:** `transaction.go:103-109`

Only checks if signature is non-empty. Does NOT verify the cryptographic signature. The real validation happens in `validateTransaction()` but someone using `IsValid()` gets a false sense of security.

---

### 23. Coinbase signature collision risk
**File:** `blockchain.go:213`

Format: `coinbase-{height}-{nanoseconds}` — if two miners mine the same height at close timestamps, signatures could collide in the mempool map.

---

### 24. External miner uses static coinbase signature
**File:** `cmd/dilithium-miner/miner.go:283`

`Signature: "coinbase"` — all coinbase transactions from the external miner have the same signature. This could cause dedup issues.

---

## Summary — Priority Patches

| Priority | Issue | File | Effort |
|----------|-------|------|--------|
| **P0** | Add API authentication | `api.go` | Medium |
| **P0** | Restrict CORS / bind to localhost | `api.go` | Easy |
| **P0** | Add request body size limits | `api.go` | Easy |
| **P1** | Validate block difficulty matches chain rules (P2P) | `network.go` | Easy |
| **P1** | Use cumulative difficulty for chain selection | `network.go` | Medium |
| **P1** | Add rate limiting | `api.go` | Medium |
| **P1** | Fix race condition in `/block/submit` | `api.go` | Easy |
| **P1** | Add chain ID to signed transaction data | `transaction.go`, `blockchain.go` | Medium |
| **P2** | Add HTTP server timeouts | `api.go` | Easy |
| **P2** | Block timestamp validation | `blockchain.go` | Easy |
| **P2** | Enforce max block size/tx count | `blockchain.go` | Easy |
| **P2** | Encrypt private keys at rest | `cmd/dilithium-cli/wallet.go` | Medium |
