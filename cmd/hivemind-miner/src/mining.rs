//! PoUW Mining Loop
//!
//! This is the core mining logic that replaces SHA-256 nonce grinding with
//! neural network backpropagation. The mining loop:
//!
//! 1. Loads model weights from the latest checkpoint
//! 2. Generates a training batch (from the assigned batch CID)
//! 3. Performs training steps (forward + backward pass)
//! 4. Hashes gradients into a Merkle tree
//! 5. Tries different nonces (dropout seeds) until the gradient commitment
//!    hash meets the difficulty target
//! 6. Submits the block with training proof

use crate::node_client::{NodeClient, TrainingAssignment, BlockSubmission};
use crate::model::{self, TrainableModel, TrainingStepResult};
use crate::gradient::{self, GradientMerkleTree};

use tch::{Device, Tensor, Kind};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::error::Error;
use log::{info, debug, warn};

/// Result of a successful mining operation
#[derive(Debug)]
pub struct MiningResult {
    pub loss: f64,
    pub nonce: i64,
    pub gradient_root: String,
    pub training_steps: u64,
    pub block_hash: String,
}

/// The minimum hash difficulty for gradient commitment (anti-spam)
const MIN_HASH_DIFFICULTY_BITS: u32 = 8;

/// Maximum nonce attempts before refreshing the work template
const MAX_NONCE_ATTEMPTS: i64 = 1000;

/// Mine a single block using Proof of Useful Work
///
/// This function implements the core PoUW mining algorithm from the Hivemind
/// whitepaper. Instead of finding a nonce that makes SHA256(block) < target,
/// the miner:
///
/// 1. Performs actual neural network training (forward + backward pass)
/// 2. Commits the gradients via a Merkle tree
/// 3. Uses the nonce as a seed for training stochasticity (dropout, augmentation)
/// 4. Finds a nonce where SHA256(prevHash || gradientRoot || nonce) < target
pub fn mine_block(
    client: &NodeClient,
    assignment: &TrainingAssignment,
    miner_address: &str,
    device: Device,
    running: &Arc<AtomicBool>,
) -> Result<MiningResult, Box<dyn Error>> {
    info!(
        "Starting PoUW mining: model={}, epoch={}, batch={}",
        assignment.model_id, assignment.epoch, assignment.batch_index
    );

    // 1. Create or load model
    let mut model = model::create_test_model(device)?;
    info!("Model created: {} parameters", model.param_count);

    // Try to load existing weights
    if !assignment.weights_cid.is_empty() {
        match client.get_weights(&assignment.weights_cid) {
            Ok(weights_data) => {
                if let Err(e) = model::load_weights(&mut model, &weights_data) {
                    warn!("Failed to load weights (using random init): {}", e);
                }
            }
            Err(e) => {
                warn!("Failed to download weights (using random init): {}", e);
            }
        }
    }

    // 2. Generate synthetic training batch
    // In production, this data comes from IPFS via the batch CID.
    // For now, generate synthetic data for pipeline testing.
    let batch_size = assignment.hyperparams.batch_size as i64;
    let input_dim = 784; // MNIST-like for test model
    let num_classes = 10;

    let input_batch = Tensor::randn(&[batch_size, input_dim], (Kind::Float, device));
    let target_batch = Tensor::randint(num_classes, &[batch_size], (Kind::Int64, device));

    // 3. Training + nonce search loop
    let mut nonce: i64 = 0;
    let mut best_loss = f64::MAX;
    let mut total_steps: u64 = 0;
    let mut final_gradient_root = String::new();

    // Get previous block hash for commitment
    let status = client.get_status()?;
    let prev_block_hash = format!("block_{}", status.block_height); // Simplified

    while running.load(Ordering::Relaxed) && nonce < MAX_NONCE_ATTEMPTS {
        // Set the nonce as a dropout/stochasticity seed
        // Different nonces explore different training paths
        tch::manual_seed(nonce);

        // USEFUL WORK: Execute training iteration (forward + backward)
        let step_result = model::training_step(
            &model,
            &input_batch,
            &target_batch,
            assignment.hyperparams.learning_rate,
        )?;

        total_steps += 1;

        debug!(
            "Training step {}: loss={:.6}, nonce={}",
            total_steps, step_result.loss, nonce
        );

        if step_result.loss < best_loss {
            best_loss = step_result.loss;
        }

        // COMMITMENT: Build gradient Merkle tree
        let gradient_hashes = gradient::hash_gradients(&step_result.gradients);
        let merkle_tree = GradientMerkleTree::new(gradient_hashes);
        let gradient_root = merkle_tree.root.clone();

        // DIFFICULTY CHECK: Does the commitment hash meet the target?
        let commitment_hash = gradient::compute_commitment(
            &prev_block_hash,
            &gradient_root,
            nonce,
        );

        if gradient::meets_difficulty(&commitment_hash, MIN_HASH_DIFFICULTY_BITS) {
            info!(
                "Found valid nonce! nonce={}, loss={:.6}, commitment={}...",
                nonce,
                step_result.loss,
                &commitment_hash[..16]
            );
            final_gradient_root = gradient_root;
            break;
        }

        nonce += 1;
    }

    if final_gradient_root.is_empty() {
        return Err("Mining interrupted or max nonce reached".into());
    }

    // 4. Save updated weights
    let new_weights = model::save_weights(&model)?;
    info!("Model weights saved: {} bytes", new_weights.len());

    // 5. Compute logits hash for Proof of Logits verification
    let output = (model.net)(&input_batch);
    let logits_flat: Vec<f64> = {
        let flat = output.view([-1]);
        let n = flat.numel().min(100) as usize;
        let mut vals = vec![0f64; n];
        flat.narrow(0, 0, n as i64).copy_data(&mut vals, n);
        vals
    };
    let logits_hash = gradient::hash_gradient(
        &logits_flat.iter().flat_map(|v| v.to_le_bytes().to_vec()).collect::<Vec<u8>>()
    );

    // 6. Submit block to the node
    let submission = BlockSubmission {
        miner_address: miner_address.to_string(),
        nonce,
        model_id: assignment.model_id.clone(),
        batch_cid: assignment.batch_cid.clone(),
        gradient_root: final_gradient_root.clone(),
        loss_score: best_loss,
        previous_loss: 0.0, // TODO: track from previous block
        weights_cid: String::new(), // TODO: upload to content store
        previous_weights_cid: assignment.weights_cid.clone(),
        epoch: assignment.epoch,
        batch_index: assignment.batch_index,
        gradient_count: model.param_count as i32,
        logits_hash,
        training_steps: total_steps,
    };

    match client.submit_block(&submission) {
        Ok(()) => {
            info!("Block submitted successfully!");
        }
        Err(e) => {
            warn!("Block submission failed (may have been orphaned): {}", e);
        }
    }

    Ok(MiningResult {
        loss: best_loss,
        nonce,
        gradient_root: final_gradient_root,
        training_steps: total_steps,
        block_hash: String::new(), // Filled by the node
    })
}
