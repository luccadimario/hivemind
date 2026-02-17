package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ============================================================================
// TRAINING TASK MANAGER
// ============================================================================
//
// The TrainingManager coordinates neural network training across the
// Hivemind network. It tracks:
//   - The active model being trained
//   - Which batches have been assigned/completed
//   - The latest model checkpoint (weights CID)
//   - Training progress (loss curve, epoch, etc.)
//
// The manager runs on every full node and stays in sync with the chain.
// When a new PoUW block is accepted, the manager updates its state.
// When a miner asks "what should I train?", the manager provides the
// next batch assignment.
// ============================================================================

// TrainingManager orchestrates model training across the network
type TrainingManager struct {
	mu sync.RWMutex

	// Active training task
	activeTask *TrainingTask

	// Historical tasks (completed or paused)
	taskHistory []*TrainingTask

	// Batch assignment tracking
	batchAssignments map[string]*BatchAssignment // batchKey -> assignment

	// Model state tracking
	latestWeightsCID string
	latestLoss       float64
	lossHistory      []LossEntry

	// Content store for model weights and data
	contentStore ContentStore

	// Persistence directory
	dataDir string

	// Training metrics
	totalBlocksTrained int64
	totalEpochsComplete int64
	trainingStartTime  time.Time
}

// BatchAssignment tracks which miner is working on which batch
type BatchAssignment struct {
	BatchCID     string `json:"batch_cid"`
	Epoch        int64  `json:"epoch"`
	BatchIndex   int64  `json:"batch_index"`
	MinerAddress string `json:"miner_address"`
	AssignedAt   int64  `json:"assigned_at"`
	CompletedAt  int64  `json:"completed_at"`
	BlockHeight  int64  `json:"block_height"` // Block that completed this batch
	Status       string `json:"status"`       // "assigned", "completed", "expired"
}

// LossEntry records loss at a specific point in training
type LossEntry struct {
	BlockHeight int64   `json:"block_height"`
	Epoch       int64   `json:"epoch"`
	BatchIndex  int64   `json:"batch_index"`
	Loss        float64 `json:"loss"`
	Timestamp   int64   `json:"timestamp"`
}

// NewTrainingManager creates a new training manager
func NewTrainingManager(dataDir string, contentStore ContentStore) *TrainingManager {
	tm := &TrainingManager{
		batchAssignments: make(map[string]*BatchAssignment),
		lossHistory:      make([]LossEntry, 0),
		contentStore:     contentStore,
		dataDir:          dataDir,
		trainingStartTime: time.Now(),
	}

	// Try to load saved state
	tm.loadState()

	return tm
}

// ============================================================================
// TASK LIFECYCLE
// ============================================================================

// CreateTask creates a new training task. In a live network, tasks would
// be proposed via governance transactions. For now, the node operator or
// a genesis configuration sets the initial task.
func (tm *TrainingManager) CreateTask(model *ModelArchitecture, datasetCID string, totalBatches, totalEpochs int64, hyperparams *TrainingHyperparams) *TrainingTask {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	taskID := generateTaskID(model.ID, datasetCID)

	task := &TrainingTask{
		ID:               taskID,
		Model:            model,
		DatasetCID:       datasetCID,
		TotalBatches:     totalBatches,
		TotalEpochs:      totalEpochs,
		CurrentEpoch:     0,
		CurrentBatch:     0,
		LatestWeightsCID: model.InitialWeightsCID,
		LatestLoss:       0,
		Hyperparams:      hyperparams,
		Status:           "active",
		CreatedAt:        time.Now().Unix(),
		CompletedAt:      -1,
	}

	// If there's an existing active task, pause it
	if tm.activeTask != nil && tm.activeTask.Status == "active" {
		tm.activeTask.Status = "paused"
		tm.taskHistory = append(tm.taskHistory, tm.activeTask)
	}

	tm.activeTask = task
	tm.latestWeightsCID = model.InitialWeightsCID
	tm.saveState()

	return task
}

// GetActiveTask returns the current training task
func (tm *TrainingManager) GetActiveTask() *TrainingTask {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.activeTask
}

// GetNextBatchAssignment provides the next training batch for a miner.
// This is what the miner calls to get its work assignment.
func (tm *TrainingManager) GetNextBatchAssignment(minerAddress string) (*BatchAssignment, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if tm.activeTask == nil || tm.activeTask.Status != "active" {
		return nil, fmt.Errorf("no active training task")
	}

	task := tm.activeTask

	// Check if current epoch is complete
	if task.CurrentBatch >= task.TotalBatches {
		task.CurrentEpoch++
		task.CurrentBatch = 0

		if task.CurrentEpoch >= task.TotalEpochs {
			task.Status = "completed"
			task.CompletedAt = time.Now().Unix()
			tm.totalEpochsComplete++
			return nil, fmt.Errorf("training task completed")
		}

		tm.totalEpochsComplete++
	}

	// Generate batch CID (deterministic from dataset + epoch + batch index)
	batchCID := generateBatchCID(task.DatasetCID, task.CurrentEpoch, task.CurrentBatch)
	batchKey := fmt.Sprintf("%s:%d:%d", task.ID, task.CurrentEpoch, task.CurrentBatch)

	assignment := &BatchAssignment{
		BatchCID:     batchCID,
		Epoch:        task.CurrentEpoch,
		BatchIndex:   task.CurrentBatch,
		MinerAddress: minerAddress,
		AssignedAt:   time.Now().Unix(),
		Status:       "assigned",
	}

	tm.batchAssignments[batchKey] = assignment

	// Advance batch counter
	task.CurrentBatch++

	return assignment, nil
}

// ============================================================================
// BLOCK PROCESSING
// ============================================================================

// ProcessPoUWBlock updates training state when a new PoUW block is accepted.
// Called by the blockchain when AppendBlock succeeds for a PoUW block.
func (tm *TrainingManager) ProcessPoUWBlock(block *Block) error {
	if block.TrainingProof == nil || !block.TrainingProof.IsPoUWBlock() {
		return nil // Not a PoUW block
	}

	tm.mu.Lock()
	defer tm.mu.Unlock()

	tp := block.TrainingProof

	// Update latest model state
	if tp.WeightsCID != "" {
		tm.latestWeightsCID = tp.WeightsCID
	}
	tm.latestLoss = tp.LossScore

	// Record loss history
	tm.lossHistory = append(tm.lossHistory, LossEntry{
		BlockHeight: block.Index,
		Epoch:       tp.Epoch,
		BatchIndex:  tp.BatchIndex,
		Loss:        tp.LossScore,
		Timestamp:   block.Timestamp,
	})

	// Keep loss history bounded
	if len(tm.lossHistory) > 10000 {
		tm.lossHistory = tm.lossHistory[len(tm.lossHistory)-5000:]
	}

	// Mark batch as completed
	if tm.activeTask != nil {
		batchKey := fmt.Sprintf("%s:%d:%d", tm.activeTask.ID, tp.Epoch, tp.BatchIndex)
		if assignment, ok := tm.batchAssignments[batchKey]; ok {
			assignment.Status = "completed"
			assignment.CompletedAt = block.Timestamp
			assignment.BlockHeight = block.Index
		}

		// Update active task state
		tm.activeTask.LatestWeightsCID = tp.WeightsCID
		tm.activeTask.LatestLoss = tp.LossScore
		tm.activeTask.BlocksTrainedCount++
	}

	tm.totalBlocksTrained++
	tm.saveState()

	return nil
}

// ============================================================================
// TRAINING METRICS
// ============================================================================

// TrainingStatus provides a snapshot of the current training progress
type TrainingStatus struct {
	HasActiveTask    bool             `json:"has_active_task"`
	ActiveTask       *TrainingTask    `json:"active_task,omitempty"`
	LatestWeightsCID string           `json:"latest_weights_cid"`
	LatestLoss       float64          `json:"latest_loss"`
	TotalBlocks      int64            `json:"total_blocks_trained"`
	TotalEpochs      int64            `json:"total_epochs_complete"`
	LossHistory      []LossEntry      `json:"loss_history"`
	TrainingUptime   string           `json:"training_uptime"`
}

// GetTrainingStatus returns the current training progress
func (tm *TrainingManager) GetTrainingStatus() *TrainingStatus {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	status := &TrainingStatus{
		HasActiveTask:    tm.activeTask != nil && tm.activeTask.Status == "active",
		ActiveTask:       tm.activeTask,
		LatestWeightsCID: tm.latestWeightsCID,
		LatestLoss:       tm.latestLoss,
		TotalBlocks:      tm.totalBlocksTrained,
		TotalEpochs:      tm.totalEpochsComplete,
		TrainingUptime:   time.Since(tm.trainingStartTime).String(),
	}

	// Return last 100 loss entries for the loss curve
	if len(tm.lossHistory) > 100 {
		status.LossHistory = tm.lossHistory[len(tm.lossHistory)-100:]
	} else {
		status.LossHistory = tm.lossHistory
	}

	return status
}

// GetLossCurve returns the full loss history for charting
func (tm *TrainingManager) GetLossCurve() []LossEntry {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	curve := make([]LossEntry, len(tm.lossHistory))
	copy(curve, tm.lossHistory)
	return curve
}

// ============================================================================
// PERSISTENCE
// ============================================================================

type trainingManagerState struct {
	ActiveTask       *TrainingTask              `json:"active_task"`
	TaskHistory      []*TrainingTask            `json:"task_history"`
	LatestWeightsCID string                     `json:"latest_weights_cid"`
	LatestLoss       float64                    `json:"latest_loss"`
	LossHistory      []LossEntry               `json:"loss_history"`
	TotalBlocks      int64                      `json:"total_blocks_trained"`
	TotalEpochs      int64                      `json:"total_epochs_complete"`
}

func (tm *TrainingManager) saveState() {
	if tm.dataDir == "" {
		return
	}

	state := &trainingManagerState{
		ActiveTask:       tm.activeTask,
		TaskHistory:      tm.taskHistory,
		LatestWeightsCID: tm.latestWeightsCID,
		LatestLoss:       tm.latestLoss,
		LossHistory:      tm.lossHistory,
		TotalBlocks:      tm.totalBlocksTrained,
		TotalEpochs:      tm.totalEpochsComplete,
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		fmt.Printf("WARNING: Failed to marshal training state: %v\n", err)
		return
	}

	path := filepath.Join(tm.dataDir, "training_state.json")
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		fmt.Printf("WARNING: Failed to write training state: %v\n", err)
		return
	}
	os.Rename(tmpPath, path)
}

func (tm *TrainingManager) loadState() {
	if tm.dataDir == "" {
		return
	}

	path := filepath.Join(tm.dataDir, "training_state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return // No saved state
	}

	var state trainingManagerState
	if err := json.Unmarshal(data, &state); err != nil {
		fmt.Printf("WARNING: Failed to parse training state: %v\n", err)
		return
	}

	tm.activeTask = state.ActiveTask
	tm.taskHistory = state.TaskHistory
	tm.latestWeightsCID = state.LatestWeightsCID
	tm.latestLoss = state.LatestLoss
	tm.lossHistory = state.LossHistory
	tm.totalBlocksTrained = state.TotalBlocks
	tm.totalEpochsComplete = state.TotalEpochs

	if tm.activeTask != nil {
		fmt.Printf("Loaded training state: task=%s, epoch=%d, loss=%.6f\n",
			tm.activeTask.ID, tm.activeTask.CurrentEpoch, tm.latestLoss)
	}
}

// ============================================================================
// HELPERS
// ============================================================================

func generateTaskID(modelID, datasetCID string) string {
	data := fmt.Sprintf("task:%s:%s:%d", modelID, datasetCID, time.Now().UnixNano())
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:16]) // 32-char hex ID
}

func generateBatchCID(datasetCID string, epoch, batchIndex int64) string {
	data := fmt.Sprintf("batch:%s:e%d:b%d", datasetCID, epoch, batchIndex)
	hash := sha256.Sum256([]byte(data))
	return "hive-batch-" + hex.EncodeToString(hash[:16])
}

// ============================================================================
// DEFAULT TRAINING CONFIGURATION
// ============================================================================

// DefaultHivemindModel returns the default model configuration for Hivemind.
// This is a small transformer model suitable for initial network testing.
// As the network grows, the model size scales up per Chinchilla laws.
func DefaultHivemindModel() *ModelArchitecture {
	return &ModelArchitecture{
		ID:             "hivemind-gpt-small-v1",
		Name:           "HivemindGPT Small v1",
		Type:           "transformer",
		ParameterCount: 125_000_000, // 125M params (GPT-2 small equivalent)
		ConfigCID:      "", // Set during genesis configuration
		InitialWeightsCID: "",
		ValidationSetCID:  "",
	}
}

// DefaultTrainingHyperparams returns sensible defaults for transformer training
func DefaultTrainingHyperparams() *TrainingHyperparams {
	return &TrainingHyperparams{
		LearningRate: 3e-4,
		BatchSize:    32,
		Optimizer:    "adamw",
		WeightDecay:  0.01,
		Beta1:        0.9,
		Beta2:        0.999,
		Epsilon:      1e-8,
		GradientClip: 1.0,
	}
}
