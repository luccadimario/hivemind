package main

import (
	"testing"
)

// ============================================================================
// POUW CONSENSUS TESTS
// ============================================================================

func TestProofTypeForHeight(t *testing.T) {
	// With PoUWForkHeight=0, all heights should be PoUW
	if GetProofTypeForHeight(0) != ProofTypePoUW {
		t.Error("Height 0 should be PoUW (fork height is 0)")
	}

	if GetProofTypeForHeight(PoUWForkHeight) != ProofTypePoUW {
		t.Errorf("Height %d should be PoUW", PoUWForkHeight)
	}

	if GetProofTypeForHeight(PoUWForkHeight + 100) != ProofTypePoUW {
		t.Error("Height after fork should be PoUW")
	}
}

func TestIsPoUWActive(t *testing.T) {
	// With PoUWForkHeight=0, PoUW is active from genesis
	if !IsPoUWActive(0) {
		t.Error("PoUW should be active at genesis (fork height is 0)")
	}

	if !IsPoUWActive(PoUWForkHeight) {
		t.Error("PoUW should be active at fork height")
	}
}

func TestTrainingProofValidation(t *testing.T) {
	// Valid proof
	proof := &TrainingProof{
		ProofType:          ProofTypePoUW,
		ModelID:            "hivemind-gpt-small-v1",
		BatchCID:           "hive-batch-abc123",
		GradientRoot:       "deadbeef" + "deadbeef" + "deadbeef" + "deadbeef" + "deadbeef" + "deadbeef" + "deadbeef" + "deadbeef",
		LossScore:          0.5,
		PreviousLoss:       0.6,
		WeightsCID:         "hive-weights-abc123",
		PreviousWeightsCID: "hive-weights-prev123",
		GradientCount:      10,
		TrainingConfig: &TrainingHyperparams{
			LearningRate: 3e-4,
			BatchSize:    32,
			Optimizer:    "adamw",
		},
	}

	if err := proof.ValidatePoUWFields(); err != nil {
		t.Errorf("Valid proof should pass validation: %v", err)
	}

	// Missing ModelID
	badProof := *proof
	badProof.ModelID = ""
	if err := badProof.ValidatePoUWFields(); err == nil {
		t.Error("Proof with empty ModelID should fail")
	}

	// Invalid learning rate
	badProof2 := *proof
	badConfig := *proof.TrainingConfig
	badConfig.LearningRate = -0.1
	badProof2.TrainingConfig = &badConfig
	if err := badProof2.ValidatePoUWFields(); err == nil {
		t.Error("Proof with negative learning rate should fail")
	}

	// Negative loss
	badProof3 := *proof
	badProof3.LossScore = -1.0
	if err := badProof3.ValidatePoUWFields(); err == nil {
		t.Error("Proof with negative loss should fail")
	}
}

func TestGradientCommitment(t *testing.T) {
	// Deterministic: same inputs = same output
	hash1 := ComputeGradientCommitment("prevhash", "gradroot", 42)
	hash2 := ComputeGradientCommitment("prevhash", "gradroot", 42)
	if hash1 != hash2 {
		t.Error("Gradient commitment should be deterministic")
	}

	// Different nonce = different hash
	hash3 := ComputeGradientCommitment("prevhash", "gradroot", 43)
	if hash1 == hash3 {
		t.Error("Different nonce should produce different commitment")
	}

	// Hash should be 64 hex chars (SHA-256)
	if len(hash1) != 64 {
		t.Errorf("Commitment hash should be 64 chars, got %d", len(hash1))
	}
}

func TestLossProgressionValidation(t *testing.T) {
	// Normal improvement
	if err := ValidateLossProgression(0.6, 0.5); err != nil {
		t.Errorf("Normal loss decrease should pass: %v", err)
	}

	// Small increase within tolerance
	if err := ValidateLossProgression(0.5, 0.54); err != nil {
		t.Errorf("Small loss increase should pass: %v", err)
	}

	// Large increase should fail
	if err := ValidateLossProgression(0.5, 0.6); err == nil {
		t.Error("Large loss increase should fail")
	}

	// Negative loss should fail
	if err := ValidateLossProgression(0.5, -0.1); err == nil {
		t.Error("Negative loss should fail")
	}
}

func TestSpotCheckIndexSelection(t *testing.T) {
	// Deterministic: same inputs = same indices
	indices1 := SelectSpotCheckIndices("blockhash", "validator", 1000)
	indices2 := SelectSpotCheckIndices("blockhash", "validator", 1000)

	if len(indices1) != len(indices2) {
		t.Error("Same inputs should produce same number of indices")
	}
	for i := range indices1 {
		if indices1[i] != indices2[i] {
			t.Error("Same inputs should produce same indices")
			break
		}
	}

	// Different validator = different indices
	indices3 := SelectSpotCheckIndices("blockhash", "other_validator", 1000)
	allSame := true
	for i := range indices1 {
		if i < len(indices3) && indices1[i] != indices3[i] {
			allSame = false
			break
		}
	}
	if allSame && len(indices1) > 1 {
		t.Error("Different validators should check different indices")
	}

	// Should have at least MinSpotCheckSamples
	indices4 := SelectSpotCheckIndices("blockhash", "validator", 10)
	if len(indices4) < MinSpotCheckSamples {
		t.Errorf("Should have at least %d samples, got %d", MinSpotCheckSamples, len(indices4))
	}

	// Indices should be sorted
	for i := 1; i < len(indices1); i++ {
		if indices1[i] < indices1[i-1] {
			t.Error("Indices should be sorted")
			break
		}
	}

	// All indices should be within range
	for _, idx := range indices1 {
		if idx < 0 || idx >= 1000 {
			t.Errorf("Index %d out of range [0, 1000)", idx)
		}
	}
}

func TestGradientAggregationIQR(t *testing.T) {
	contributions := []GradientContribution{
		{MinerAddress: "miner1", LossScore: 0.50},
		{MinerAddress: "miner2", LossScore: 0.51},
		{MinerAddress: "miner3", LossScore: 0.52},
		{MinerAddress: "miner4", LossScore: 0.49},
		{MinerAddress: "miner5", LossScore: 0.53},
		// Outlier (poisoned gradient)
		{MinerAddress: "miner6", LossScore: 5.00},
	}

	accepted, rejected := AggregateGradients(contributions)

	if len(rejected) == 0 {
		t.Error("IQR filter should reject the outlier")
	}

	// The outlier (loss=5.0) should be rejected
	for _, r := range rejected {
		if r.LossScore != 5.0 {
			t.Errorf("Only the outlier should be rejected, got loss=%f", r.LossScore)
		}
	}

	if len(accepted) != 5 {
		t.Errorf("Expected 5 accepted, got %d", len(accepted))
	}
}

func TestLogitsHash(t *testing.T) {
	logits := []float64{0.1, 0.2, 0.3, 0.4, 0.5}

	hash1 := ComputeLogitsHash("model1", "valset1", logits)
	hash2 := ComputeLogitsHash("model1", "valset1", logits)

	if hash1 != hash2 {
		t.Error("Logits hash should be deterministic")
	}

	// Different logits = different hash
	logits2 := []float64{0.1, 0.2, 0.3, 0.4, 0.6}
	hash3 := ComputeLogitsHash("model1", "valset1", logits2)
	if hash1 == hash3 {
		t.Error("Different logits should produce different hash")
	}
}

// ============================================================================
// MERKLE TREE TESTS
// ============================================================================

func TestMerkleTreeConstruction(t *testing.T) {
	hashes := []string{
		HashGradientTensor([]byte("gradient_layer_0")),
		HashGradientTensor([]byte("gradient_layer_1")),
		HashGradientTensor([]byte("gradient_layer_2")),
		HashGradientTensor([]byte("gradient_layer_3")),
	}

	tree, err := NewMerkleTree(hashes)
	if err != nil {
		t.Fatalf("Failed to build Merkle tree: %v", err)
	}

	if tree.GetRoot() == "" {
		t.Error("Merkle root should not be empty")
	}

	if len(tree.Leaves) != 4 {
		t.Errorf("Expected 4 leaves, got %d", len(tree.Leaves))
	}
}

func TestMerkleProofVerification(t *testing.T) {
	hashes := []string{
		HashGradientTensor([]byte("gradient_0")),
		HashGradientTensor([]byte("gradient_1")),
		HashGradientTensor([]byte("gradient_2")),
		HashGradientTensor([]byte("gradient_3")),
		HashGradientTensor([]byte("gradient_4")),
		HashGradientTensor([]byte("gradient_5")),
		HashGradientTensor([]byte("gradient_6")),
		HashGradientTensor([]byte("gradient_7")),
	}

	tree, err := NewMerkleTree(hashes)
	if err != nil {
		t.Fatalf("Failed to build Merkle tree: %v", err)
	}

	// Verify proof for each leaf
	for i := 0; i < len(hashes); i++ {
		proof, err := tree.GenerateProof(i)
		if err != nil {
			t.Fatalf("Failed to generate proof for leaf %d: %v", i, err)
		}

		if !VerifyMerkleProof(proof) {
			t.Errorf("Proof verification failed for leaf %d", i)
		}
	}
}

func TestMerkleProofTampered(t *testing.T) {
	hashes := []string{
		HashGradientTensor([]byte("gradient_0")),
		HashGradientTensor([]byte("gradient_1")),
		HashGradientTensor([]byte("gradient_2")),
		HashGradientTensor([]byte("gradient_3")),
	}

	tree, _ := NewMerkleTree(hashes)
	proof, _ := tree.GenerateProof(0)

	// Tamper with the leaf hash
	proof.LeafHash = "tampered_hash"
	if VerifyMerkleProof(proof) {
		t.Error("Tampered proof should not verify")
	}
}

func TestBuildGradientMerkleTree(t *testing.T) {
	tensors := [][]byte{
		{1, 2, 3, 4},
		{5, 6, 7, 8},
		{9, 10, 11, 12},
	}

	tree, root, err := BuildGradientMerkleTree(tensors)
	if err != nil {
		t.Fatalf("Failed to build gradient Merkle tree: %v", err)
	}

	if root == "" {
		t.Error("Root should not be empty")
	}

	if tree.GetRoot() != root {
		t.Error("Root from tree and returned root should match")
	}
}

// ============================================================================
// CONTENT STORE TESTS
// ============================================================================

func TestLocalContentStore(t *testing.T) {
	// Create temp directory for test
	tmpDir := t.TempDir()

	store, err := NewLocalContentStore(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create local store: %v", err)
	}

	// Test Put and Get
	data := []byte("test model weights data")
	cid, err := store.Put(data)
	if err != nil {
		t.Fatalf("Failed to put data: %v", err)
	}

	if cid == "" {
		t.Error("CID should not be empty")
	}

	// Test Has
	has, err := store.Has(cid)
	if err != nil || !has {
		t.Error("Store should have the data we just put")
	}

	// Test Get
	retrieved, err := store.Get(cid)
	if err != nil {
		t.Fatalf("Failed to get data: %v", err)
	}

	if string(retrieved) != string(data) {
		t.Error("Retrieved data should match stored data")
	}

	// Test Has for non-existent
	has, err = store.Has("nonexistent-cid")
	if has {
		t.Error("Store should not have non-existent CID")
	}

	// Test Stats
	stats, err := store.Stats()
	if err != nil {
		t.Fatalf("Failed to get stats: %v", err)
	}

	if stats.NumObjects < 1 {
		t.Error("Should have at least 1 object")
	}

	if stats.Backend != "local" {
		t.Errorf("Backend should be 'local', got '%s'", stats.Backend)
	}
}

// ============================================================================
// TRAINING MANAGER TESTS
// ============================================================================

func TestTrainingManagerLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewLocalContentStore(tmpDir)
	tm := NewTrainingManager(tmpDir, store)

	// No active task initially
	if tm.GetActiveTask() != nil {
		t.Error("Should have no active task initially")
	}

	// Create a task
	model := DefaultHivemindModel()
	hyperparams := DefaultTrainingHyperparams()
	task := tm.CreateTask(model, "dataset-cid-123", 100, 10, hyperparams)

	if task == nil {
		t.Fatal("Task creation should succeed")
	}

	if task.Status != "active" {
		t.Errorf("New task should be active, got '%s'", task.Status)
	}

	// Get active task
	active := tm.GetActiveTask()
	if active == nil || active.ID != task.ID {
		t.Error("Should return the created task")
	}

	// Get batch assignment
	assignment, err := tm.GetNextBatchAssignment("miner123")
	if err != nil {
		t.Fatalf("Batch assignment should succeed: %v", err)
	}

	if assignment.MinerAddress != "miner123" {
		t.Error("Assignment should be for the requesting miner")
	}

	if assignment.Status != "assigned" {
		t.Error("Assignment status should be 'assigned'")
	}

	// Get training status
	status := tm.GetTrainingStatus()
	if !status.HasActiveTask {
		t.Error("Should report active task")
	}
}

// ============================================================================
// PoUW BLOCK HASH TESTS
// ============================================================================

func TestPoUWBlockHash(t *testing.T) {
	block := &Block{
		Index:        1,
		Timestamp:    1000000,
		Transactions: []*Transaction{},
		PreviousHash: "prevhash123",
		Nonce:        42,
		Difficulty:   6,
		TrainingProof: &TrainingProof{
			ProofType:    ProofTypePoUW,
			ModelID:      "model1",
			BatchCID:     "batch1",
			GradientRoot: "gradroot1",
			LossScore:    0.5,
		},
	}

	hash := block.CalculateHash()
	if hash == "" {
		t.Error("Block hash should not be empty")
	}

	// Hash should be deterministic
	hash2 := block.CalculateHash()
	if hash != hash2 {
		t.Error("Block hash should be deterministic")
	}

	// Changing training proof should change hash
	block.TrainingProof.LossScore = 0.6
	hash3 := block.CalculateHash()
	if hash == hash3 {
		t.Error("Different training proof should produce different hash")
	}
}
