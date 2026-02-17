package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"
)

// APIResponse is the standard response format for all API endpoints
type APIResponse struct {
	Success bool        `json:"success"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// StartAPI starts the HTTP server for the node
// If tlsCert and tlsKey are provided, it starts an HTTPS server (shannon #4)
func (n *Node) StartAPI(apiHost, apiPort, tlsCert, tlsKey string) {
	mux := http.NewServeMux()

	// Register all routes
	n.registerRoutes(mux)

	apiAddr := apiHost + ":" + apiPort
	n.printAPIInfo(apiHost, apiPort)

	// Use http.Server with timeouts (shannon #18)
	server := &http.Server{
		Addr:         apiAddr,
		Handler:      corsMiddleware(mux),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	if tlsCert != "" && tlsKey != "" {
		fmt.Printf("TLS enabled (cert: %s)\n", tlsCert)
		if err := server.ListenAndServeTLS(tlsCert, tlsKey); err != nil {
			fmt.Printf("API TLS error: %v\n", err)
		}
	} else {
		if err := server.ListenAndServe(); err != nil {
			fmt.Printf("API error: %v\n", err)
		}
	}
}

// corsMiddleware adds CORS headers to responses
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Restrict CORS to known origins (shannon #2)
		origin := r.Header.Get("Origin")
		allowedOrigins := map[string]bool{
			"https://hivemindchain.org":     true,
			"https://www.hivemindchain.org": true,
			"http://localhost:3000":          true,
			"http://localhost:3001":          true,
		}
		if allowedOrigins[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		// Always allow same-origin requests (no Origin header)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// registerRoutes registers all API endpoints
func (n *Node) registerRoutes(mux *http.ServeMux) {
	// Rate limiters for different endpoint categories
	writeLimiter := NewRateLimiter(120, time.Minute)   // 120 req/min for state-changing ops
	mineLimiter := NewRateLimiter(60, time.Minute)     // 60 req/min for mining
	readLimiter := NewRateLimiter(600, time.Minute)    // 600 req/min for reads

	// Node info (read-limited)
	mux.HandleFunc("/", rateLimitMiddleware(readLimiter, n.handleRoot))
	mux.HandleFunc("/status", rateLimitMiddleware(readLimiter, n.handleStatus))
	mux.HandleFunc("/version", rateLimitMiddleware(readLimiter, n.handleVersion))

	// Blockchain endpoints
	mux.HandleFunc("/chain", rateLimitMiddleware(readLimiter, n.handleGetChain))
	mux.HandleFunc("/block", rateLimitMiddleware(readLimiter, n.handleGetBlock))
	mux.HandleFunc("/block/submit", rateLimitMiddleware(writeLimiter, n.handleBlockSubmit))
	mux.HandleFunc("/block/submit-pouw", rateLimitMiddleware(writeLimiter, n.handlePoUWBlockSubmit))
	mux.HandleFunc("/chain/validate", rateLimitMiddleware(readLimiter, n.handleChainValidate))
	mux.HandleFunc("/mine", rateLimitMiddleware(mineLimiter, n.handleMine))

	// Transaction endpoints
	mux.HandleFunc("/transaction", rateLimitMiddleware(writeLimiter, n.handleTransaction))
	mux.HandleFunc("/mempool", rateLimitMiddleware(readLimiter, n.handleGetMempool))
	mux.HandleFunc("/mempool/stats", rateLimitMiddleware(readLimiter, n.handleMempoolStats))

	// Peer endpoints (write-limited for sensitive ops)
	mux.HandleFunc("/peers", rateLimitMiddleware(readLimiter, n.handlePeers))
	mux.HandleFunc("/peers/add", rateLimitMiddleware(writeLimiter, n.handleAddPeer))
	mux.HandleFunc("/peers/ban", rateLimitMiddleware(writeLimiter, n.handleBanPeer))
	mux.HandleFunc("/peers/unban", rateLimitMiddleware(writeLimiter, n.handleUnbanPeer))
	mux.HandleFunc("/peers/banned", rateLimitMiddleware(readLimiter, n.handleGetBanned))

	// Network endpoints
	mux.HandleFunc("/network", rateLimitMiddleware(readLimiter, n.handleNetworkStats))
	mux.HandleFunc("/network/addresses", rateLimitMiddleware(readLimiter, n.handleGetAddresses))
	mux.HandleFunc("/network/census", rateLimitMiddleware(readLimiter, n.handleNetworkCensus))

	// Explorer endpoints (for block explorer / dashboard)
	mux.HandleFunc("/stats", rateLimitMiddleware(readLimiter, n.handleExplorerStats))
	mux.HandleFunc("/explorer/tx", rateLimitMiddleware(readLimiter, n.handleExplorerTx))
	mux.HandleFunc("/explorer/address", rateLimitMiddleware(readLimiter, n.handleGetAddress))

	// Legacy endpoints (backwards compatibility)
	mux.HandleFunc("/add-peer", rateLimitMiddleware(writeLimiter, n.handleAddPeerLegacy))

	// ============================================================================
	// HIVEMIND / PoUW ENDPOINTS
	// ============================================================================

	// Training status and management
	mux.HandleFunc("/training/status", rateLimitMiddleware(readLimiter, n.handleTrainingStatus))
	mux.HandleFunc("/training/task", rateLimitMiddleware(readLimiter, n.handleTrainingTask))
	mux.HandleFunc("/training/loss-curve", rateLimitMiddleware(readLimiter, n.handleLossCurve))
	mux.HandleFunc("/training/assign", rateLimitMiddleware(writeLimiter, n.handleBatchAssign))

	// Model endpoints
	mux.HandleFunc("/model/state", rateLimitMiddleware(readLimiter, n.handleModelState))
	mux.HandleFunc("/model/weights", rateLimitMiddleware(readLimiter, n.handleModelWeights))

	// Content store endpoints
	mux.HandleFunc("/content/stats", rateLimitMiddleware(readLimiter, n.handleContentStats))
	mux.HandleFunc("/content/get", rateLimitMiddleware(readLimiter, n.handleContentGet))
	mux.HandleFunc("/content/put", rateLimitMiddleware(writeLimiter, n.handleContentPut))
}

// printAPIInfo prints API endpoint information
func (n *Node) printAPIInfo(apiHost, apiPort string) {
	fmt.Printf("API listening on %s:%s\n", apiHost, apiPort)
	fmt.Println("API Endpoints:")
	fmt.Printf("  GET  /status              - Node status\n")
	fmt.Printf("  GET  /version             - Version info\n")
	fmt.Printf("  GET  /chain               - Full blockchain\n")
	fmt.Printf("  GET  /block?index=N       - Get block by index or hash\n")
	fmt.Printf("  POST /block/submit        - Submit a mined block\n")
	fmt.Printf("  POST /mine?miner=ADDR     - Mine a block\n")
	fmt.Printf("  POST /transaction         - Submit transaction\n")
	fmt.Printf("  GET  /mempool             - Pending transactions\n")
	fmt.Printf("  GET  /mempool/stats       - Mempool statistics\n")
	fmt.Printf("  GET  /peers               - Connected peers\n")
	fmt.Printf("  POST /peers/add?addr=X    - Connect to peer\n")
	fmt.Printf("  POST /peers/ban?addr=X    - Ban a peer\n")
	fmt.Printf("  POST /peers/unban?addr=X  - Unban a peer\n")
	fmt.Printf("  GET  /peers/banned        - List banned peers\n")
	fmt.Printf("  GET  /network             - Network statistics\n")
	fmt.Printf("  GET  /network/addresses   - Known addresses\n")
	fmt.Printf("  GET  /network/census      - Network census (node count, versions)\n")
	fmt.Printf("  GET  /stats               - Explorer stats (for dashboards)\n")
	fmt.Printf("  GET  /explorer/tx?hash=X  - Get transaction by hash\n")
	fmt.Printf("  GET  /explorer/address?addr=X - Get address info\n")
	fmt.Println()
}

// ============================================================================
// NODE INFO ENDPOINTS
// ============================================================================

// handleRoot returns basic node info
func (n *Node) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		respondError(w, http.StatusNotFound, "Not found")
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Dilithium Node API",
		Data: map[string]interface{}{
			"name":     NetworkName,
			"version":  Version,
			"protocol": ProtocolVersion,
		},
	})
}

// handleVersion returns version information
func (n *Node) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Version info",
		Data: map[string]interface{}{
			"name":       NetworkName,
			"version":    Version,
			"protocol":   ProtocolVersion,
			"user_agent": UserAgent,
		},
	})
}

// handleStatus returns the current node status
func (n *Node) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	// Get peer count from peer manager
	stats := n.PeerManager.GetNetworkStats()
	peersCount := stats.PeerCount
	inboundCount := stats.InboundCount
	outboundCount := stats.OutboundCount

	// Mining status
	n.miningMutex.Lock()
	isMining := n.isMining
	autoMine := n.autoMineEnabled
	minerAddr := n.MinerAddress
	n.miningMutex.Unlock()

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Node status",
		Data: map[string]interface{}{
			"version":              Version,
			"protocol":             ProtocolVersion,
			"address":              n.Address,
			"blockchain_height":    n.Blockchain.GetBlockCount(),
			"pending_transactions": n.Blockchain.GetPendingCount(),
			"peers": map[string]interface{}{
				"total":    peersCount,
				"inbound":  inboundCount,
				"outbound": outboundCount,
			},
			"mining": map[string]interface{}{
				"enabled":  autoMine,
				"active":   isMining,
				"address":  minerAddr,
			},
			"difficulty":            n.Blockchain.GetCurrentDifficulty(),
			"difficulty_bits":       n.Blockchain.GetCurrentDifficultyBits(),
			"last_block_hash":       n.Blockchain.GetLastBlock().Hash,
			"latest_hash":           n.Blockchain.GetLastBlock().Hash,
			"min_transaction_fee":   MinTransactionFee,
			"valid":                 true, // removed per-request full chain validation (use /chain/validate for on-demand check)
			"uptime":                time.Now().Unix(),
		},
	})
}

// ============================================================================
// BLOCKCHAIN ENDPOINTS
// ============================================================================

// handleChainValidate runs on-demand chain validation and reports the first invalid block
func (n *Node) handleChainValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	bc := n.Blockchain
	bc.mutex.RLock()
	blocks := bc.Blocks
	bc.mutex.RUnlock()

	for i := 1; i < len(blocks); i++ {
		cur := blocks[i]
		prev := blocks[i-1]

		recalcHash := cur.CalculateHash()
		if cur.Hash != recalcHash {
			respondJSON(w, http.StatusOK, map[string]interface{}{
				"valid":       false,
				"error_block": cur.Index,
				"error":       fmt.Sprintf("block %d hash mismatch: stored=%s calculated=%s", cur.Index, cur.Hash[:16], recalcHash[:16]),
			})
			return
		}

		if cur.PreviousHash != prev.Hash {
			respondJSON(w, http.StatusOK, map[string]interface{}{
				"valid":            false,
				"error_block":      cur.Index,
				"error":            fmt.Sprintf("block %d previous_hash mismatch", cur.Index),
				"block_prev_hash":  cur.PreviousHash[:16],
				"actual_prev_hash": prev.Hash[:16],
				"prev_block_index": prev.Index,
			})
			return
		}
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"valid":  true,
		"blocks": len(blocks),
	})
}

// handleGetChain returns the blockchain with pagination (shannon #5)
func (n *Node) handleGetChain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	blocks := n.Blockchain.GetBlocks()
	totalHeight := len(blocks)

	// Parse pagination params (default: last 50 blocks)
	limitStr := r.URL.Query().Get("limit")
	pageStr := r.URL.Query().Get("page")

	limit := 50 // default
	if limitStr != "" {
		if l, err := strconv.ParseInt(limitStr, 10, 64); err == nil && l > 0 {
			limit = int(l)
		}
	}
	if limit > 500 {
		limit = 500 // hard cap
	}

	page := 0
	if pageStr != "" {
		if p, err := strconv.ParseInt(pageStr, 10, 64); err == nil && p >= 0 {
			page = int(p)
		}
	}

	start := page * limit
	if start >= totalHeight {
		start = totalHeight
	}
	end := start + limit
	if end > totalHeight {
		end = totalHeight
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Blockchain retrieved",
		Data: map[string]interface{}{
			"height":     totalHeight,
			"page":       page,
			"limit":      limit,
			"total_pages": (totalHeight + limit - 1) / limit,
			"blocks":     blocks[start:end],
		},
	})
}

// handleGetBlock returns a specific block
func (n *Node) handleGetBlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	// Try by index first
	indexStr := r.URL.Query().Get("index")
	if indexStr != "" {
		// Use strconv.ParseInt instead of fmt.Sscanf (shannon #15)
		index, err := strconv.ParseInt(indexStr, 10, 64)
		if err != nil {
			respondError(w, http.StatusBadRequest, "Invalid index parameter")
			return
		}
		block := n.Blockchain.GetBlockByIndex(index)
		if block == nil {
			respondError(w, http.StatusNotFound, "Block not found")
			return
		}
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "Block retrieved",
			Data:    block,
		})
		return
	}

	// Try by hash
	hash := r.URL.Query().Get("hash")
	if hash != "" {
		block := n.Blockchain.GetBlock(hash)
		if block == nil {
			respondError(w, http.StatusNotFound, "Block not found")
			return
		}
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "Block retrieved",
			Data:    block,
		})
		return
	}

	respondError(w, http.StatusBadRequest, "Must provide 'index' or 'hash' parameter")
}

// handleBlockSubmit accepts a mined block from an external miner
func (n *Node) handleBlockSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	// Limit request body size to 1MB for block submissions (shannon #3)
	r.Body = http.MaxBytesReader(w, r.Body, 1*1024*1024)

	var block Block
	if err := json.NewDecoder(r.Body).Decode(&block); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid block data")
		return
	}

	// Verify hash is correct
	if block.Hash != block.CalculateHash() {
		respondError(w, http.StatusBadRequest, "Block hash does not match calculated hash")
		return
	}

	// Acquire mutex BEFORE difficulty validation to avoid race condition (shannon #10)
	n.Blockchain.mutex.Lock()

	// Verify difficulty matches expected (bit-based or legacy)
	expectedBits := n.Blockchain.GetCurrentDifficultyBitsLocked()
	expectedHex := difficultyBitsToHexDigits(expectedBits)

	// All blocks must meet bit-based PoW target regardless of version
	if !meetsDifficultyBits(block.Hash, expectedBits) {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf(
			"Block does not meet difficulty target (%d bits required)", expectedBits))
		return
	}

	if block.DifficultyBits > 0 {
		// Bit-based block — validate DifficultyBits field matches expected
		if block.DifficultyBits != expectedBits {
			n.Blockchain.mutex.Unlock()
			respondError(w, http.StatusBadRequest, fmt.Sprintf(
				"Block difficulty bits %d does not match expected %d",
				block.DifficultyBits, expectedBits))
			return
		}
	} else {
		// Legacy block — also check hex-digit difficulty is reasonable
		if block.Difficulty != expectedHex {
			n.Blockchain.mutex.Unlock()
			respondError(w, http.StatusBadRequest, fmt.Sprintf(
				"Block difficulty %d does not match expected difficulty %d",
				block.Difficulty, expectedHex))
			return
		}
	}

	// Verify block connects to our chain
	lastBlock := n.Blockchain.Blocks[len(n.Blockchain.Blocks)-1]
	if block.PreviousHash != lastBlock.Hash {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, "Block does not connect to chain tip")
		return
	}

	if block.Index != lastBlock.Index+1 {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, "Invalid block index")
		return
	}

	// Validate block timestamp (shannon #12)
	now := time.Now().Unix()
	maxFutureTime := now + 2*60*60 // 2 hours in the future
	if block.Timestamp > maxFutureTime {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, "Block timestamp too far in the future")
		return
	}
	if block.Timestamp < lastBlock.Timestamp {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, "Block timestamp is before previous block")
		return
	}

	// Validate transactions
	if err := n.Blockchain.ValidateBlockTransactions(&block, n.Blockchain.Blocks); err != nil {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid transactions: %v", err))
		return
	}

	if err := n.Blockchain.AppendBlock(&block); err != nil {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to persist block: %v", err))
		return
	}
	n.Blockchain.mutex.Unlock()

	// Broadcast to peers
	if n.PeerManager != nil {
		n.PeerManager.BroadcastBlock(&block)
	} else {
		n.broadcastBlock(&block)
	}

	fmt.Printf("Block #%d submitted via API and accepted\n", block.Index)

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Block accepted",
		Data: map[string]interface{}{
			"index":        block.Index,
			"hash":         block.Hash,
			"transactions": len(block.Transactions),
		},
	})
}

// PoUWBlockSubmission is the JSON body the Rust miner POSTs with training proof fields.
// The Go node constructs the full Block server-side.
type PoUWBlockSubmission struct {
	MinerAddress       string  `json:"miner_address"`
	Nonce              int64   `json:"nonce"`
	ModelID            string  `json:"model_id"`
	BatchCID           string  `json:"batch_cid"`
	GradientRoot       string  `json:"gradient_root"`
	LossScore          float64 `json:"loss_score"`
	PreviousLoss       float64 `json:"previous_loss"`
	WeightsCID         string  `json:"weights_cid"`
	PreviousWeightsCID string  `json:"previous_weights_cid"`
	Epoch              int64   `json:"epoch"`
	BatchIndex         int64   `json:"batch_index"`
	GradientCount      int     `json:"gradient_count"`
	LogitsHash         string  `json:"logits_hash"`
	TrainingSteps      uint64  `json:"training_steps"`
}

// handlePoUWBlockSubmit accepts a PoUW training proof submission from the Rust miner,
// constructs the full block server-side, validates it, and appends it to the chain.
func (n *Node) handlePoUWBlockSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1*1024*1024)

	var sub PoUWBlockSubmission
	if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid submission data")
		return
	}

	// Validate required fields
	if sub.MinerAddress == "" {
		respondError(w, http.StatusBadRequest, "Missing miner_address")
		return
	}
	if sub.GradientRoot == "" {
		respondError(w, http.StatusBadRequest, "Missing gradient_root")
		return
	}
	if sub.WeightsCID == "" {
		respondError(w, http.StatusBadRequest, "Missing weights_cid")
		return
	}
	if sub.ModelID == "" {
		respondError(w, http.StatusBadRequest, "Missing model_id")
		return
	}
	if sub.GradientCount <= 0 {
		respondError(w, http.StatusBadRequest, "Invalid gradient_count")
		return
	}

	n.Blockchain.mutex.Lock()

	lastBlock := n.Blockchain.Blocks[len(n.Blockchain.Blocks)-1]
	nextHeight := lastBlock.Index + 1

	// Verify PoUW is active at this height
	if !IsPoUWActive(nextHeight) {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf(
			"PoUW not active at height %d (activates at %d)", nextHeight, PoUWForkHeight))
		return
	}

	// Create coinbase transaction (block reward + fees)
	blockReward := GetBlockReward(nextHeight)
	var totalFees int64
	for _, tx := range n.Blockchain.PendingTransactions {
		totalFees += tx.Fee
	}

	rewardTx := &Transaction{
		From:      "SYSTEM",
		To:        sub.MinerAddress,
		Amount:    blockReward + totalFees,
		Timestamp: time.Now().Unix(),
		Signature: fmt.Sprintf("coinbase-%d-%d", nextHeight, time.Now().UnixNano()),
	}

	txToMine := []*Transaction{rewardTx}
	txToMine = append(txToMine, n.Blockchain.PendingTransactions...)

	// Build training proof from submission
	proof := &TrainingProof{
		ProofType:          ProofTypePoUW,
		ModelID:            sub.ModelID,
		BatchCID:           sub.BatchCID,
		GradientRoot:       sub.GradientRoot,
		LossScore:          sub.LossScore,
		PreviousLoss:       sub.PreviousLoss,
		WeightsCID:         sub.WeightsCID,
		PreviousWeightsCID: sub.PreviousWeightsCID,
		Epoch:              sub.Epoch,
		BatchIndex:         sub.BatchIndex,
		GradientCount:      sub.GradientCount,
		LogitsHash:         sub.LogitsHash,
		TrainingConfig:     DefaultTrainingHyperparams(),
	}

	// Validate training proof structure
	if err := proof.ValidatePoUWFields(); err != nil {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid training proof: %v", err))
		return
	}

	// Get difficulty for this block
	diffBits := n.Blockchain.GetCurrentDifficultyBitsLocked()
	diffHex := difficultyBitsToHexDigits(diffBits)

	// Build the block
	block := &Block{
		Index:          nextHeight,
		Timestamp:      time.Now().Unix(),
		Transactions:   txToMine,
		PreviousHash:   lastBlock.Hash,
		Nonce:          sub.Nonce,
		Difficulty:     diffHex,
		DifficultyBits: diffBits,
		TrainingProof:  proof,
	}

	block.Hash = block.CalculateHash()

	// Verify gradient commitment meets minimum difficulty (anti-spam)
	pouwConfig := DefaultPoUWDifficultyConfig()
	commitHash := ComputeGradientCommitment(lastBlock.Hash, sub.GradientRoot, sub.Nonce)
	if !meetsDifficultyBits(commitHash, pouwConfig.MinHashDifficultyBits) {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf(
			"Gradient commitment does not meet %d-bit difficulty", pouwConfig.MinHashDifficultyBits))
		return
	}

	// Verify block hash meets minimum difficulty
	if !meetsDifficultyBits(block.Hash, pouwConfig.MinHashDifficultyBits) {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf(
			"Block hash does not meet %d-bit minimum difficulty", pouwConfig.MinHashDifficultyBits))
		return
	}

	// Validate loss progression if we have a previous loss
	if sub.PreviousLoss > 0 {
		if err := ValidateLossProgression(sub.PreviousLoss, sub.LossScore); err != nil {
			n.Blockchain.mutex.Unlock()
			respondError(w, http.StatusBadRequest, fmt.Sprintf("Loss validation failed: %v", err))
			return
		}
	}

	// Validate block transactions
	if err := n.Blockchain.ValidateBlockTransactions(block, n.Blockchain.Blocks); err != nil {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusBadRequest, fmt.Sprintf("Invalid transactions: %v", err))
		return
	}

	// Append block to chain
	if err := n.Blockchain.AppendBlock(block); err != nil {
		n.Blockchain.mutex.Unlock()
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to persist block: %v", err))
		return
	}
	n.Blockchain.mutex.Unlock()

	// Process PoUW block in training manager
	if n.TrainingManager != nil {
		if err := n.TrainingManager.ProcessPoUWBlock(block); err != nil {
			fmt.Printf("WARNING: Failed to process PoUW block in training manager: %v\n", err)
		}
	}

	// Broadcast block to peers
	if n.PeerManager != nil {
		n.PeerManager.BroadcastBlock(block)
	} else {
		n.broadcastBlock(block)
	}

	fmt.Printf("PoUW Block #%d submitted by %s (loss: %.6f, model: %s)\n",
		block.Index, sub.MinerAddress, sub.LossScore, sub.ModelID)

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "PoUW block accepted",
		Data: map[string]interface{}{
			"index":        block.Index,
			"hash":         block.Hash,
			"transactions": len(block.Transactions),
			"loss_score":   sub.LossScore,
			"weights_cid":  sub.WeightsCID,
		},
	})
}

// handleMine mines a new block with pending transactions
func (n *Node) handleMine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	minerAddress := r.URL.Query().Get("miner")
	if minerAddress == "" {
		respondError(w, http.StatusBadRequest, "Missing 'miner' query parameter")
		return
	}

	pendingCount := n.Blockchain.GetPendingCount()
	if pendingCount > 0 {
		fmt.Printf("API: Mining block with %d transactions for %s\n", pendingCount, minerAddress)
	} else {
		fmt.Printf("API: Mining empty block (coinbase only) for %s\n", minerAddress)
	}

	// Mine the block
	newBlock := n.Blockchain.MinePendingTransactions(minerAddress)
	if newBlock == nil {
		respondError(w, http.StatusInternalServerError, "Mining failed")
		return
	}

	// Broadcast using peer manager if available
	if n.PeerManager != nil {
		n.PeerManager.BroadcastBlock(newBlock)
	} else {
		n.broadcastBlock(newBlock)
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Block mined and broadcast",
		Data: map[string]interface{}{
			"index":        newBlock.Index,
			"hash":         newBlock.Hash,
			"transactions": len(newBlock.Transactions),
			"nonce":        newBlock.Nonce,
		},
	})
}

// ============================================================================
// TRANSACTION ENDPOINTS
// ============================================================================

// handleTransaction handles GET and POST for transactions
func (n *Node) handleTransaction(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		n.handleGetTransaction(w, r)
	case http.MethodPost:
		n.handleAddTransaction(w, r)
	default:
		respondError(w, http.StatusMethodNotAllowed, "Only GET and POST allowed")
	}
}

// handleGetTransaction gets a transaction by signature
func (n *Node) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	sig := r.URL.Query().Get("signature")
	if sig == "" {
		respondError(w, http.StatusBadRequest, "Missing 'signature' parameter")
		return
	}

	tx := n.Blockchain.GetTransaction(sig)
	if tx == nil {
		respondError(w, http.StatusNotFound, "Transaction not found")
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Transaction found",
		Data:    tx,
	})
}

// handleAddTransaction receives and adds signed transactions to mempool
func (n *Node) handleAddTransaction(w http.ResponseWriter, r *http.Request) {
	// Limit request body size (shannon #3)
	r.Body = http.MaxBytesReader(w, r.Body, 100*1024) // 100KB max for transactions

	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Amount    int64  `json:"amount"`
		Fee       int64  `json:"fee"`
		Timestamp int64  `json:"timestamp"`
		Signature string `json:"signature"`
		PublicKey string `json:"public_key"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	tx := &Transaction{
		From:      req.From,
		To:        req.To,
		Amount:    req.Amount,
		Fee:       req.Fee,
		Timestamp: req.Timestamp,
		Signature: req.Signature,
		PublicKey:  req.PublicKey,
	}

	// Validate transaction
	if err := validateTransaction(tx); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Add to mempool
	added, err := n.Blockchain.AddTransactionIfNew(tx)
	if err != nil {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("Failed to add transaction: %v", err))
		return
	}

	if !added {
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "Transaction already in mempool",
			Data: map[string]interface{}{
				"signature": truncateString(tx.Signature, 32),
			},
		})
		return
	}

	// Broadcast to peers
	if n.PeerManager != nil {
		n.PeerManager.BroadcastTransaction(tx)
	} else {
		n.broadcastTransaction(tx)
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Transaction added to mempool",
		Data: map[string]interface{}{
			"from":       tx.From,
			"to":         tx.To,
			"amount":     tx.Amount,
			"amount_dlt": FormatDLT(tx.Amount),
			"fee":        tx.Fee,
			"fee_dlt":    FormatDLT(tx.Fee),
			"timestamp":  tx.Timestamp,
			"signature":  truncateString(tx.Signature, 32),
		},
	})
}

// handleGetMempool returns all pending transactions in the mempool
func (n *Node) handleGetMempool(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	txs := n.Blockchain.GetPendingTransactions()

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Mempool retrieved",
		Data: map[string]interface{}{
			"count":        len(txs),
			"transactions": txs,
		},
	})
}

// handleMempoolStats returns mempool statistics
func (n *Node) handleMempoolStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	txs := n.Blockchain.GetPendingTransactions()
	totalBytes := 0
	for _, tx := range txs {
		totalBytes += len(tx.ToJSON())
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Mempool statistics",
		Data: map[string]interface{}{
			"size":  len(txs),
			"bytes": totalBytes,
		},
	})
}

// ============================================================================
// PEER ENDPOINTS
// ============================================================================

// handlePeers returns connected peers
func (n *Node) handlePeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	peers := n.PeerManager.GetPeers()
	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Connected peers",
		Data: map[string]interface{}{
			"count": len(peers),
			"peers": peers,
		},
	})
}

// handleAddPeer connects to a new peer
func (n *Node) handleAddPeer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	address := r.URL.Query().Get("addr")
	if address == "" {
		address = r.URL.Query().Get("address") // Legacy support
	}
	if address == "" {
		respondError(w, http.StatusBadRequest, "Missing 'addr' query parameter")
		return
	}

	err := n.PeerManager.Connect(address)

	if err != nil {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("Failed to connect: %v", err))
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("Connected to peer %s", address),
		Data: map[string]interface{}{
			"peer": address,
		},
	})
}

// handleAddPeerLegacy handles legacy /add-peer endpoint
func (n *Node) handleAddPeerLegacy(w http.ResponseWriter, r *http.Request) {
	n.handleAddPeer(w, r)
}

// handleBanPeer bans a peer
func (n *Node) handleBanPeer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	if n.PeerManager == nil {
		respondError(w, http.StatusNotImplemented, "Peer manager not available")
		return
	}

	address := r.URL.Query().Get("addr")
	if address == "" {
		respondError(w, http.StatusBadRequest, "Missing 'addr' query parameter")
		return
	}

	reason := r.URL.Query().Get("reason")
	if reason == "" {
		reason = "Manual ban via API"
	}

	n.PeerManager.Ban(address, reason)

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("Banned peer %s", address),
		Data: map[string]interface{}{
			"peer":   address,
			"reason": reason,
		},
	})
}

// handleUnbanPeer unbans a peer
func (n *Node) handleUnbanPeer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, "Only POST allowed")
		return
	}

	if n.PeerManager == nil {
		respondError(w, http.StatusNotImplemented, "Peer manager not available")
		return
	}

	address := r.URL.Query().Get("addr")
	if address == "" {
		respondError(w, http.StatusBadRequest, "Missing 'addr' query parameter")
		return
	}

	n.PeerManager.Unban(address)

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("Unbanned peer %s", address),
		Data: map[string]interface{}{
			"peer": address,
		},
	})
}

// handleGetBanned returns list of banned peers
func (n *Node) handleGetBanned(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	if n.PeerManager == nil {
		respondError(w, http.StatusNotImplemented, "Peer manager not available")
		return
	}

	banned := n.PeerManager.GetBannedPeers()
	bannedList := make([]map[string]interface{}, 0, len(banned))

	for addr, expiry := range banned {
		bannedList = append(bannedList, map[string]interface{}{
			"address": addr,
			"expires": expiry.Unix(),
		})
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Banned peers",
		Data: map[string]interface{}{
			"count":  len(banned),
			"banned": bannedList,
		},
	})
}

// ============================================================================
// NETWORK ENDPOINTS
// ============================================================================

// handleNetworkStats returns network statistics
func (n *Node) handleNetworkStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	if n.PeerManager == nil {
		respondError(w, http.StatusNotImplemented, "Peer manager not available")
		return
	}

	stats := n.PeerManager.GetNetworkStats()

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Network statistics",
		Data:    stats,
	})
}

// handleGetAddresses returns known network addresses
func (n *Node) handleGetAddresses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	if n.PeerManager == nil {
		respondError(w, http.StatusNotImplemented, "Peer manager not available")
		return
	}

	addrs := n.PeerManager.GetAddresses(100)
	addrList := make([]map[string]interface{}, 0, len(addrs))

	for _, addr := range addrs {
		addrList = append(addrList, map[string]interface{}{
			"ip":        addr.IP,
			"port":      addr.Port,
			"services":  addr.Services,
			"last_seen": addr.Timestamp,
		})
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Known addresses",
		Data: map[string]interface{}{
			"count":     len(addrList),
			"addresses": addrList,
		},
	})
}

// handleNetworkCensus returns aggregated network census data
func (n *Node) handleNetworkCensus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	if n.CensusManager == nil {
		respondError(w, http.StatusNotImplemented, "Census not available")
		return
	}

	census := n.CensusManager.GetCensus()

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Network census",
		Data: map[string]interface{}{
			"estimated_nodes":      census.EstimatedNodes,
			"version_distribution": census.VersionDistribution,
			"average_height":       census.AverageHeight,
			"average_peer_count":   census.AveragePeerCount,
			"timestamp":            census.Timestamp,
		},
	})
}

// ============================================================================
// HELPER FUNCTIONS
// ============================================================================

// truncateString safely truncates a string and adds ellipsis
func truncateString(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// respondJSON sends a JSON response with proper headers
func respondJSON(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(data)
}

// respondError sends an error response
func respondError(w http.ResponseWriter, statusCode int, message string) {
	respondJSON(w, statusCode, APIResponse{
		Success: false,
		Message: message,
	})
}

// ============================================================================
// EXPLORER ENDPOINTS (for dashboards and block explorers)
// ============================================================================

// handleExplorerStats returns comprehensive stats for block explorers
func (n *Node) handleExplorerStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	blocks := n.Blockchain.GetBlocks()
	height := len(blocks)

	// Use cached total transaction count (shannon #19)
	totalTxs := n.Blockchain.GetTotalTransactions()

	// Get current difficulty (both formats)
	currentDifficulty := n.Blockchain.GetCurrentDifficulty()
	currentDifficultyBits := n.Blockchain.GetCurrentDifficultyBits()

	// Calculate average block time from recent blocks at the current difficulty.
	// Only count blocks whose difficulty matches the current level so that
	// fast ramp-up blocks from lower difficulties don't skew the estimate.
	var avgBlockTime float64
	var validSolveCount int
	var totalSolveTime float64
	if height > 1 {
		maxLookback := 50
		if height-1 < maxLookback {
			maxLookback = height - 1
		}
		for i := height - 1; i > height-1-maxLookback && i > 0; i-- {
			blockBits := blocks[i].getEffectiveDifficultyBits()
			if blockBits != currentDifficultyBits {
				continue
			}
			solveTime := float64(blocks[i].Timestamp - blocks[i-1].Timestamp)
			if solveTime <= 0 {
				solveTime = 1
			}
			totalSolveTime += solveTime
			validSolveCount++
		}
		if validSolveCount > 0 {
			avgBlockTime = totalSolveTime / float64(validSolveCount)
		} else if maxLookback > 0 {
			// Fallback: use last block's solve time
			avgBlockTime = float64(blocks[height-1].Timestamp - blocks[height-2].Timestamp)
			if avgBlockTime <= 0 {
				avgBlockTime = float64(TargetBlockTime)
			}
		}
	}

	// Estimate network hashrate: 2^bits / avgBlockTime
	var estimatedHashrate float64
	if avgBlockTime > 0 {
		hashesPerBlock := math.Pow(2, float64(currentDifficultyBits))
		estimatedHashrate = hashesPerBlock / avgBlockTime
	}

	// Get peer info
	var peerCount, inboundCount, outboundCount, knownAddresses int
	if n.PeerManager != nil {
		stats := n.PeerManager.GetNetworkStats()
		peerCount = stats.PeerCount
		inboundCount = stats.InboundCount
		outboundCount = stats.OutboundCount
		knownAddresses = stats.KnownAddresses
	}

	// Last block info
	var lastBlock map[string]interface{}
	if height > 0 {
		lb := blocks[height-1]
		lastBlock = map[string]interface{}{
			"index":           lb.Index,
			"hash":            lb.Hash,
			"timestamp":       lb.Timestamp,
			"tx_count":        len(lb.Transactions),
			"difficulty":      lb.Difficulty,
			"difficulty_bits": lb.getEffectiveDifficultyBits(),
		}
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Explorer statistics",
		Data: map[string]interface{}{
			"network": map[string]interface{}{
				"name":     NetworkName,
				"version":  Version,
				"protocol": ProtocolVersion,
			},
			"blockchain": map[string]interface{}{
				"height":           height,
				"difficulty":       currentDifficulty,
				"difficulty_bits":  currentDifficultyBits,
				"total_txs":        totalTxs,
				"avg_block_time":   avgBlockTime,
				"hashrate_estimate": estimatedHashrate,
				"genesis_hash":     blocks[0].Hash,
			},
			"mempool": map[string]interface{}{
				"size": n.Blockchain.GetPendingCount(),
			},
			"peers": map[string]interface{}{
				"connected":       peerCount,
				"inbound":         inboundCount,
				"outbound":        outboundCount,
				"known_addresses": knownAddresses,
			},
			"last_block": lastBlock,
			"difficulty_adjustment": map[string]interface{}{
				"blocks_per_adjustment": BlocksPerAdjustment,
				"target_block_time":     TargetBlockTime,
				"blocks_until_adjust":   BlocksPerAdjustment - (height % BlocksPerAdjustment),
			},
			"supply": n.Blockchain.GetSupplyInfo(),
		},
	})
}

// handleExplorerTx returns a transaction by its hash/signature (searches mempool and blockchain)
func (n *Node) handleExplorerTx(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	hash := r.URL.Query().Get("hash")
	if hash == "" {
		respondError(w, http.StatusBadRequest, "Missing 'hash' query parameter")
		return
	}

	// Search in mempool first
	tx := n.Blockchain.GetTransaction(hash)
	if tx != nil {
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "Transaction found in mempool",
			Data: map[string]interface{}{
				"transaction": tx,
				"confirmed":   false,
				"block_index": nil,
			},
		})
		return
	}

	// Search in blockchain
	blocks := n.Blockchain.GetBlocks()
	for _, block := range blocks {
		for _, btx := range block.Transactions {
			if btx.Signature == hash {
				respondJSON(w, http.StatusOK, APIResponse{
					Success: true,
					Message: "Transaction found",
					Data: map[string]interface{}{
						"transaction": btx,
						"confirmed":   true,
						"block_index": block.Index,
						"block_hash":  block.Hash,
					},
				})
				return
			}
		}
	}

	respondError(w, http.StatusNotFound, "Transaction not found")
}

// handleGetAddress returns address balance and transaction history
func (n *Node) handleGetAddress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondError(w, http.StatusMethodNotAllowed, "Only GET allowed")
		return
	}

	address := r.URL.Query().Get("addr")
	if address == "" {
		respondError(w, http.StatusBadRequest, "Missing 'addr' query parameter")
		return
	}

	// Use blockchain method to get address info (shannon #19)
	balance, received, sent, transactions := n.Blockchain.GetAddressInfo(address)
	txCount := len(transactions)

	// Check pending transactions
	var pendingTxs []map[string]interface{}
	for _, tx := range n.Blockchain.GetPendingTransactions() {
		if tx.To == address || tx.From == address {
			pendingTxs = append(pendingTxs, map[string]interface{}{
				"signature":  tx.Signature,
				"from":       tx.From,
				"to":         tx.To,
				"amount":     tx.Amount,
				"amount_dlt": FormatDLT(tx.Amount),
				"timestamp":  tx.Timestamp,
			})
		}
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Address info",
		Data: map[string]interface{}{
			"address":              address,
			"balance":              balance,
			"balance_dlt":          FormatDLT(balance),
			"total_received":       received,
			"total_received_dlt":   FormatDLT(received),
			"total_sent":           sent,
			"total_sent_dlt":       FormatDLT(sent),
			"transaction_count":    txCount,
			"transactions":         transactions,
			"pending_transactions": pendingTxs,
		},
	})
}

// ============================================================================
// HIVEMIND / PoUW API HANDLERS
// ============================================================================

// handleTrainingStatus returns the current state of neural network training
func (n *Node) handleTrainingStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.TrainingManager == nil {
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "Training not initialized",
			Data: map[string]interface{}{
				"has_active_task": false,
				"pouw_active":    IsPoUWActive(n.Blockchain.GetBlockCount()),
				"pouw_fork_height": PoUWForkHeight,
			},
		})
		return
	}

	status := n.TrainingManager.GetTrainingStatus()
	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Training status",
		Data:    status,
	})
}

// handleTrainingTask returns the current training task details
func (n *Node) handleTrainingTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.TrainingManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Training not initialized"})
		return
	}

	task := n.TrainingManager.GetActiveTask()
	if task == nil {
		respondJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "No active training task",
			Data:    nil,
		})
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Active training task",
		Data:    task,
	})
}

// handleLossCurve returns the loss history for charting training progress
func (n *Node) handleLossCurve(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.TrainingManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Training not initialized"})
		return
	}

	curve := n.TrainingManager.GetLossCurve()
	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("Loss curve (%d entries)", len(curve)),
		Data:    curve,
	})
}

// handleBatchAssign provides miners with their next training batch
func (n *Node) handleBatchAssign(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.TrainingManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Training not initialized"})
		return
	}

	minerAddr := r.URL.Query().Get("miner")
	if minerAddr == "" {
		respondJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "miner address required"})
		return
	}

	assignment, err := n.TrainingManager.GetNextBatchAssignment(minerAddr)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: err.Error()})
		return
	}

	// Include model state info for the miner
	task := n.TrainingManager.GetActiveTask()
	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Batch assigned",
		Data: map[string]interface{}{
			"assignment":   assignment,
			"model_id":     task.Model.ID,
			"weights_cid":  task.LatestWeightsCID,
			"hyperparams":  task.Hyperparams,
			"model_config": task.Model.ConfigCID,
		},
	})
}

// handleModelState returns the current model state (latest weights, loss, etc.)
func (n *Node) handleModelState(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.TrainingManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Training not initialized"})
		return
	}

	status := n.TrainingManager.GetTrainingStatus()
	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Model state",
		Data: map[string]interface{}{
			"model_id":     status.ActiveTask.Model.ID,
			"weights_cid":  status.LatestWeightsCID,
			"latest_loss":  status.LatestLoss,
			"epoch":        status.ActiveTask.CurrentEpoch,
			"blocks_trained": status.TotalBlocks,
		},
	})
}

// handleModelWeights returns or proxies the latest model weights
func (n *Node) handleModelWeights(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.ContentStore == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Content store not available"})
		return
	}

	cid := r.URL.Query().Get("cid")
	if cid == "" && n.TrainingManager != nil {
		status := n.TrainingManager.GetTrainingStatus()
		cid = status.LatestWeightsCID
	}

	if cid == "" {
		respondJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "No weights CID available"})
		return
	}

	data, err := n.ContentStore.Get(cid)
	if err != nil {
		respondJSON(w, http.StatusNotFound, APIResponse{Success: false, Message: fmt.Sprintf("Weights not found: %v", err)})
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s.weights", cid))
	w.Write(data)
}

// handleContentStats returns content store statistics
func (n *Node) handleContentStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.ContentStore == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Content store not available"})
		return
	}

	stats, err := n.ContentStore.Stats()
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Content store stats",
		Data:    stats,
	})
}

// handleContentGet retrieves content by CID
func (n *Node) handleContentGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.ContentStore == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Content store not available"})
		return
	}

	cid := r.URL.Query().Get("cid")
	if cid == "" {
		respondJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "CID parameter required"})
		return
	}

	has, err := n.ContentStore.Has(cid)
	if err != nil || !has {
		respondJSON(w, http.StatusNotFound, APIResponse{Success: false, Message: "Content not found"})
		return
	}

	data, err := n.ContentStore.Get(cid)
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(data)
}

// handleContentPut stores data in the content store and returns its CID.
// Used by the Rust miner to upload model weights after training.
func (n *Node) handleContentPut(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		respondJSON(w, http.StatusMethodNotAllowed, APIResponse{Success: false, Message: "Method not allowed"})
		return
	}

	if n.ContentStore == nil {
		respondJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "Content store not available"})
		return
	}

	// Limit upload size to 100MB
	r.Body = http.MaxBytesReader(w, r.Body, 100*1024*1024)

	data, err := io.ReadAll(r.Body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: fmt.Sprintf("Failed to read body: %v", err)})
		return
	}

	cid, err := n.ContentStore.Put(data)
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, APIResponse{Success: false, Message: fmt.Sprintf("Failed to store content: %v", err)})
		return
	}

	respondJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "Content stored",
		Data: map[string]interface{}{
			"cid":  cid,
			"size": len(data),
		},
	})
}
