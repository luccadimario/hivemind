package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

// ============================================================================
// PROOF OF USEFUL WORK (PoUW) CONSENSUS
// ============================================================================
//
// This file implements the core PoUW consensus mechanism for Hivemind.
// Mining = neural network training. Instead of grinding SHA-256 nonces,
// miners perform forward/backward passes on model batches and commit
// gradient hashes to the blockchain.
//
// The system maintains backward compatibility with legacy PoW blocks
// via a ProofType field and fork height activation.
// ============================================================================

// Fork activation constants
const (
	// PoUWForkHeight is the block height at which PoUW consensus activates.
	// Before this height, legacy SHA-256 PoW is used.
	// Set high enough for the chain to bootstrap with PoW miners initially.
	// Once the network has sufficient GPU miners running the Rust miner,
	// a governance vote can trigger the transition.
	PoUWForkHeight = 100

	// ProofTypePoW indicates a legacy SHA-256 proof-of-work block
	ProofTypePoW = "pow"

	// ProofTypePoUW indicates a proof-of-useful-work (training) block
	ProofTypePoUW = "pouw"

	// SpotCheckPercentage is the fraction of batch data points validators
	// re-compute during verification (0.01 = 1%)
	SpotCheckPercentage = 0.01

	// MinSpotCheckSamples is the minimum number of samples to check
	// regardless of batch size
	MinSpotCheckSamples = 5

	// MaxLossIncrease is the maximum allowed loss increase between blocks.
	// If a block claims improvement but loss goes up by more than this,
	// the block is rejected (anti-poisoning).
	MaxLossIncrease = 0.05

	// GradientToleranceEpsilon is the floating-point tolerance for
	// comparing spot-checked gradients against claimed gradients.
	// This accounts for non-determinism in GPU floating-point operations.
	GradientToleranceEpsilon = 1e-5

	// MaxGradientStaleness is how many blocks old a gradient root can be
	// before it's considered stale
	MaxGradientStaleness = 10
)

// ============================================================================
// PoUW BLOCK FIELDS
// ============================================================================

// TrainingProof contains the proof-of-useful-work data embedded in each block.
// This is the evidence that a miner actually performed neural network training.
type TrainingProof struct {
	// ProofType distinguishes PoW blocks from PoUW blocks
	ProofType string `json:"proof_type"`

	// ModelID is the unique identifier (or IPFS CID) for the neural network
	// architecture being trained. All miners in a training round work on
	// the same model.
	ModelID string `json:"model_id,omitempty"`

	// BatchCID is the IPFS Content ID of the specific dataset slice
	// used for this block's training step.
	BatchCID string `json:"batch_cid,omitempty"`

	// GradientRoot is the Merkle root of the computed gradients.
	// This allows efficient partial verification via spot checks.
	GradientRoot string `json:"gradient_root,omitempty"`

	// LossScore is the loss value after the training step.
	// Used to track model improvement and detect poisoning.
	LossScore float64 `json:"loss_score,omitempty"`

	// PreviousLoss is the loss before this training step.
	// The delta (PreviousLoss - LossScore) measures training progress.
	PreviousLoss float64 `json:"previous_loss,omitempty"`

	// WeightsCID is the IPFS CID of the updated model weights
	// produced by this training step.
	WeightsCID string `json:"weights_cid,omitempty"`

	// PreviousWeightsCID is the weights CID the miner started from.
	// Validators use this to verify the miner trained from the correct state.
	PreviousWeightsCID string `json:"previous_weights_cid,omitempty"`

	// Epoch is the training epoch number within the current task.
	Epoch int64 `json:"epoch,omitempty"`

	// BatchIndex identifies which batch within the epoch was trained.
	BatchIndex int64 `json:"batch_index,omitempty"`

	// TrainingConfig holds hyperparameters used for this training step.
	TrainingConfig *TrainingHyperparams `json:"training_config,omitempty"`

	// GradientCount is the number of gradient tensors in the Merkle tree.
	GradientCount int `json:"gradient_count,omitempty"`

	// LogitsHash is a SHA-256 hash of the model's output logits on a
	// deterministic validation set. Used for "Proof of Logits" fast verification.
	LogitsHash string `json:"logits_hash,omitempty"`

	// MinerGPUInfo is optional metadata about the miner's hardware.
	MinerGPUInfo string `json:"miner_gpu_info,omitempty"`
}

// TrainingHyperparams stores the training configuration for reproducibility
type TrainingHyperparams struct {
	LearningRate float64 `json:"learning_rate"`
	BatchSize    int     `json:"batch_size"`
	Optimizer    string  `json:"optimizer"` // "sgd", "adam", "adamw"
	WeightDecay  float64 `json:"weight_decay,omitempty"`
	Momentum     float64 `json:"momentum,omitempty"`
	Beta1        float64 `json:"beta1,omitempty"`
	Beta2        float64 `json:"beta2,omitempty"`
	Epsilon      float64 `json:"epsilon,omitempty"`
	GradientClip float64 `json:"gradient_clip,omitempty"`
	DropoutSeed  int64   `json:"dropout_seed,omitempty"`
}

// ============================================================================
// PoUW BLOCK VALIDATION
// ============================================================================

// IsPoUWBlock returns true if this block uses proof-of-useful-work
func (tp *TrainingProof) IsPoUWBlock() bool {
	return tp != nil && tp.ProofType == ProofTypePoUW
}

// ValidatePoUWFields performs structural validation of a PoUW block's
// training proof fields. This does NOT verify the actual training work
// (that requires spot checks), only that the claimed proof is well-formed.
func (tp *TrainingProof) ValidatePoUWFields() error {
	if tp == nil {
		return fmt.Errorf("training proof is nil")
	}

	if tp.ProofType != ProofTypePoUW {
		return fmt.Errorf("invalid proof type: %s", tp.ProofType)
	}

	if tp.ModelID == "" {
		return fmt.Errorf("PoUW block missing ModelID")
	}

	if tp.BatchCID == "" {
		return fmt.Errorf("PoUW block missing BatchCID")
	}

	if tp.GradientRoot == "" {
		return fmt.Errorf("PoUW block missing GradientRoot")
	}

	if tp.WeightsCID == "" {
		return fmt.Errorf("PoUW block missing WeightsCID")
	}

	if tp.PreviousWeightsCID == "" {
		return fmt.Errorf("PoUW block missing PreviousWeightsCID")
	}

	if tp.LossScore < 0 {
		return fmt.Errorf("PoUW block has negative LossScore: %f", tp.LossScore)
	}

	if tp.GradientCount <= 0 {
		return fmt.Errorf("PoUW block has invalid GradientCount: %d", tp.GradientCount)
	}

	if tp.TrainingConfig == nil {
		return fmt.Errorf("PoUW block missing TrainingConfig")
	}

	if tp.TrainingConfig.LearningRate <= 0 || tp.TrainingConfig.LearningRate > 1.0 {
		return fmt.Errorf("invalid learning rate: %f", tp.TrainingConfig.LearningRate)
	}

	if tp.TrainingConfig.BatchSize <= 0 {
		return fmt.Errorf("invalid batch size: %d", tp.TrainingConfig.BatchSize)
	}

	return nil
}

// ============================================================================
// GRADIENT COMMITMENT HASH
// ============================================================================

// ComputeGradientCommitment creates a deterministic hash commitment
// of gradient data. This binds the gradient computation to the block hash,
// ensuring a miner must have performed the actual training to produce it.
//
// commitment = SHA256(prevBlockHash || gradientRoot || nonce)
func ComputeGradientCommitment(prevBlockHash string, gradientRoot string, nonce int64) string {
	nonceBytes := make([]byte, 8)
	binary.LittleEndian.PutUint64(nonceBytes, uint64(nonce))

	data := []byte(prevBlockHash)
	data = append(data, []byte(gradientRoot)...)
	data = append(data, nonceBytes...)

	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// ComputePoUWBlockHash creates the block hash for a PoUW block.
// This extends the standard block hash with training proof data,
// binding the training work to the block's identity.
//
// hash = SHA256(index || timestamp || txJSON || prevHash || nonce ||
//               difficulty || modelID || batchCID || gradientRoot || lossScore)
func ComputePoUWBlockHash(b *Block) string {
	txJSON, _ := json.Marshal(b.Transactions)

	blockData := fmt.Sprintf("%d%d%s%s%d%d",
		b.Index, b.Timestamp, string(txJSON),
		b.PreviousHash, b.Nonce, b.Difficulty)

	if b.TrainingProof != nil && b.TrainingProof.IsPoUWBlock() {
		tp := b.TrainingProof
		blockData += fmt.Sprintf("%s%s%s%.10f",
			tp.ModelID, tp.BatchCID, tp.GradientRoot, tp.LossScore)
	}

	hash := sha256.Sum256([]byte(blockData))
	return hex.EncodeToString(hash[:])
}

// ============================================================================
// SPOT CHECK VERIFICATION
// ============================================================================

// SpotCheckResult represents the outcome of verifying a subset of a miner's
// claimed gradients against recomputed values.
type SpotCheckResult struct {
	// Passed is true if all checked samples match within tolerance
	Passed bool `json:"passed"`

	// SamplesChecked is the number of data points verified
	SamplesChecked int `json:"samples_checked"`

	// SamplesFailed is the number that didn't match
	SamplesFailed int `json:"samples_failed"`

	// MaxDeviation is the largest absolute difference found
	MaxDeviation float64 `json:"max_deviation"`

	// MeanDeviation is the average absolute difference
	MeanDeviation float64 `json:"mean_deviation"`

	// CheckedIndices are the batch indices that were spot-checked
	CheckedIndices []int `json:"checked_indices"`

	// LossVerified is true if the claimed loss matches the recomputed loss
	LossVerified bool `json:"loss_verified"`
}

// SelectSpotCheckIndices deterministically selects which batch indices
// to verify. Uses the block hash as a seed to prevent miners from
// predicting which samples will be checked.
//
// The seed is derived from: SHA256(blockHash || validatorAddress)
// This ensures different validators check different samples.
func SelectSpotCheckIndices(blockHash string, validatorAddr string, batchSize int) []int {
	// Derive deterministic seed from block hash and validator
	seedData := blockHash + validatorAddr
	seedHash := sha256.Sum256([]byte(seedData))
	seed := binary.LittleEndian.Uint64(seedHash[:8])

	// Calculate how many samples to check
	numChecks := int(math.Ceil(float64(batchSize) * SpotCheckPercentage))
	if numChecks < MinSpotCheckSamples {
		numChecks = MinSpotCheckSamples
	}
	if numChecks > batchSize {
		numChecks = batchSize
	}

	// Use the seed to select indices (Fisher-Yates style)
	indices := make([]int, batchSize)
	for i := range indices {
		indices[i] = i
	}

	// Deterministic shuffle using seed
	for i := batchSize - 1; i > 0; i-- {
		// Simple LCG for deterministic pseudo-random
		seed = seed*6364136223846793005 + 1442695040888963407
		j := int(seed % uint64(i+1))
		indices[i], indices[j] = indices[j], indices[i]
	}

	selected := indices[:numChecks]
	sort.Ints(selected)
	return selected
}

// ============================================================================
// LOSS TRACKING & ANTI-POISONING
// ============================================================================

// ValidateLossProgression checks that a new block's loss is consistent
// with the claimed training progress. This detects poisoning attacks
// where a miner submits gradients that degrade the model.
func ValidateLossProgression(previousLoss, currentLoss float64) error {
	// Allow some increase due to noise, but reject large regressions
	if currentLoss > previousLoss+MaxLossIncrease {
		return fmt.Errorf("loss increased too much: %.6f -> %.6f (max increase: %.6f)",
			previousLoss, currentLoss, MaxLossIncrease)
	}

	// Reject negative loss (should never happen with standard loss functions)
	if currentLoss < 0 {
		return fmt.Errorf("negative loss value: %.6f", currentLoss)
	}

	// Reject NaN/Inf
	if math.IsNaN(currentLoss) || math.IsInf(currentLoss, 0) {
		return fmt.Errorf("invalid loss value: %.6f", currentLoss)
	}

	return nil
}

// ============================================================================
// FEDERATED GRADIENT AGGREGATION (FedECPA)
// ============================================================================

// GradientContribution represents a single miner's gradient submission
// for federated aggregation.
type GradientContribution struct {
	MinerAddress string  `json:"miner_address"`
	GradientRoot string  `json:"gradient_root"`
	LossScore    float64 `json:"loss_score"`
	BlockHeight  int64   `json:"block_height"`
}

// AggregateGradients implements FedECPA-style gradient aggregation
// with IQR filtering to detect and exclude outlier gradients.
//
// This is used when multiple miners submit training work for the same
// batch. The network aggregates their gradients, filtering out
// contributions that deviate too far from the median (potential poisoning).
func AggregateGradients(contributions []GradientContribution) ([]GradientContribution, []GradientContribution) {
	if len(contributions) <= 2 {
		// Not enough data for IQR filtering
		return contributions, nil
	}

	// Sort by loss score to find IQR
	sorted := make([]GradientContribution, len(contributions))
	copy(sorted, contributions)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].LossScore < sorted[j].LossScore
	})

	n := len(sorted)
	q1Idx := n / 4
	q3Idx := 3 * n / 4

	q1 := sorted[q1Idx].LossScore
	q3 := sorted[q3Idx].LossScore
	iqr := q3 - q1

	// IQR fence: standard 1.5x IQR outlier detection
	lowerFence := q1 - 1.5*iqr
	upperFence := q3 + 1.5*iqr

	var accepted, rejected []GradientContribution
	for _, c := range contributions {
		if c.LossScore >= lowerFence && c.LossScore <= upperFence {
			accepted = append(accepted, c)
		} else {
			rejected = append(rejected, c)
		}
	}

	return accepted, rejected
}

// ============================================================================
// PROOF OF LOGITS (Fast Verification)
// ============================================================================

// ComputeLogitsHash generates a hash of the model's output logits
// on a deterministic validation set. This allows validators to quickly
// verify that a miner's model produces correct outputs without
// re-running the full training step.
//
// logitsHash = SHA256(modelID || validationSetCID || logitValues...)
func ComputeLogitsHash(modelID string, validationSetCID string, logitValues []float64) string {
	h := sha256.New()
	h.Write([]byte(modelID))
	h.Write([]byte(validationSetCID))

	for _, v := range logitValues {
		buf := make([]byte, 8)
		binary.LittleEndian.PutUint64(buf, math.Float64bits(v))
		h.Write(buf)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// ============================================================================
// PoUW DIFFICULTY
// ============================================================================

// PoUW difficulty is dual:
// 1. Training difficulty: how many gradient steps must produce loss below target
// 2. Hash difficulty: the gradient commitment hash must still meet a minimum
//    SHA-256 difficulty to prevent spam (much lower than pure PoW difficulty)
//
// The nonce serves as a seed for training stochasticity (dropout masks,
// data augmentation, batch ordering). Different nonces = different training
// paths. The miner tries different nonces until they find one where:
//   a) The training produces a gradient commitment hash below target
//   b) The loss score meets the minimum improvement threshold

// PoUWDifficultyConfig controls how PoUW difficulty is calibrated
type PoUWDifficultyConfig struct {
	// MinHashDifficultyBits is the minimum SHA-256 difficulty for the
	// gradient commitment hash. Lower than pure PoW since training
	// itself is the real work.
	MinHashDifficultyBits int `json:"min_hash_difficulty_bits"`

	// TargetLossImprovement is the minimum loss decrease per block
	TargetLossImprovement float64 `json:"target_loss_improvement"`

	// MaxTrainingStepsPerBlock limits computation per block
	MaxTrainingStepsPerBlock int `json:"max_training_steps_per_block"`
}

// DefaultPoUWDifficultyConfig returns sensible defaults for PoUW difficulty
func DefaultPoUWDifficultyConfig() *PoUWDifficultyConfig {
	return &PoUWDifficultyConfig{
		MinHashDifficultyBits:    8, // Much easier than PoW (just anti-spam)
		TargetLossImprovement:    0.001,
		MaxTrainingStepsPerBlock: 100,
	}
}

// ============================================================================
// TRAINING TASK TYPES
// ============================================================================

// ModelArchitecture describes a neural network architecture
type ModelArchitecture struct {
	// ID is a unique identifier for this architecture
	ID string `json:"id"`

	// Name is a human-readable name (e.g., "HivemindGPT-7B")
	Name string `json:"name"`

	// Type is the model family: "transformer", "cnn", "mlp", etc.
	Type string `json:"type"`

	// ParameterCount is the total trainable parameters
	ParameterCount int64 `json:"parameter_count"`

	// ConfigCID is the IPFS CID of the full architecture config
	// (e.g., a JSON file describing layers, dimensions, etc.)
	ConfigCID string `json:"config_cid"`

	// InitialWeightsCID is the IPFS CID of the initial (random) weights
	InitialWeightsCID string `json:"initial_weights_cid"`

	// ValidationSetCID is the IPFS CID of the held-out validation set
	// used for Proof of Logits verification
	ValidationSetCID string `json:"validation_set_cid"`
}

// TrainingTask represents a training job distributed across the network
type TrainingTask struct {
	// ID is a unique identifier for this task
	ID string `json:"id"`

	// Model is the architecture being trained
	Model *ModelArchitecture `json:"model"`

	// DatasetCID is the IPFS CID of the full training dataset
	DatasetCID string `json:"dataset_cid"`

	// TotalBatches is the number of data batches in the dataset
	TotalBatches int64 `json:"total_batches"`

	// TotalEpochs is the target number of training epochs
	TotalEpochs int64 `json:"total_epochs"`

	// CurrentEpoch tracks the current epoch
	CurrentEpoch int64 `json:"current_epoch"`

	// CurrentBatch tracks the next batch to be assigned
	CurrentBatch int64 `json:"current_batch"`

	// LatestWeightsCID is the most recent weight checkpoint
	LatestWeightsCID string `json:"latest_weights_cid"`

	// LatestLoss is the most recent loss score
	LatestLoss float64 `json:"latest_loss"`

	// Hyperparams are the default training hyperparameters
	Hyperparams *TrainingHyperparams `json:"hyperparams"`

	// Status is "pending", "active", "completed", "paused"
	Status string `json:"status"`

	// CreatedAt is the block height when this task was created
	CreatedAt int64 `json:"created_at"`

	// CompletedAt is the block height when training finished (-1 if ongoing)
	CompletedAt int64 `json:"completed_at"`

	// BlocksTrainedCount is how many blocks have contributed training
	BlocksTrainedCount int64 `json:"blocks_trained_count"`
}

// ============================================================================
// HELPER: Determine proof type for a block height
// ============================================================================

// GetProofTypeForHeight returns the expected proof type for a given block height
func GetProofTypeForHeight(height int64) string {
	if height < PoUWForkHeight {
		return ProofTypePoW
	}
	return ProofTypePoUW
}

// IsPoUWActive returns true if PoUW consensus is active at the given height
func IsPoUWActive(height int64) bool {
	return height >= PoUWForkHeight
}
