//! Training Batch Serialization & Deserialization
//!
//! Handles converting training data between byte buffers (fetched from
//! the content store / IPFS) and tch Tensors for model training.
//!
//! Batch wire format (little-endian i64 tokens):
//!   [input_ids: batch_size * seq_len i64s] [target_ids: batch_size * seq_len i64s]
//!   Total size = 2 * batch_size * seq_len * 8 bytes

use tch::{Device, Kind, Tensor};
use std::error::Error;

/// A training batch of token IDs for language model training
pub struct TrainingBatch {
    /// Input token IDs — shape [batch_size, seq_len], Kind::Int64
    pub input_ids: Tensor,
    /// Target token IDs — shape [batch_size, seq_len], Kind::Int64
    pub target_ids: Tensor,
}

/// Deserialize a training batch from raw bytes.
///
/// Expected format: little-endian i64 values, first half input_ids, second half target_ids.
/// Total byte length must equal `2 * batch_size * seq_len * 8`.
pub fn deserialize_batch(
    data: &[u8],
    batch_size: i64,
    seq_len: i64,
    device: Device,
) -> Result<TrainingBatch, Box<dyn Error>> {
    let tokens_per_half = (batch_size * seq_len) as usize;
    let expected_bytes = tokens_per_half * 2 * 8;

    if data.len() != expected_bytes {
        return Err(format!(
            "Batch data size mismatch: got {} bytes, expected {} (batch_size={}, seq_len={})",
            data.len(),
            expected_bytes,
            batch_size,
            seq_len
        )
        .into());
    }

    let input_bytes = &data[..tokens_per_half * 8];
    let target_bytes = &data[tokens_per_half * 8..];

    let input_vals: Vec<i64> = input_bytes
        .chunks_exact(8)
        .map(|chunk| i64::from_le_bytes(chunk.try_into().unwrap()))
        .collect();

    let target_vals: Vec<i64> = target_bytes
        .chunks_exact(8)
        .map(|chunk| i64::from_le_bytes(chunk.try_into().unwrap()))
        .collect();

    let input_ids = Tensor::from_slice(&input_vals)
        .view([batch_size, seq_len])
        .to_device(device);
    let target_ids = Tensor::from_slice(&target_vals)
        .view([batch_size, seq_len])
        .to_device(device);

    Ok(TrainingBatch {
        input_ids,
        target_ids,
    })
}

/// Serialize a training batch to raw bytes (little-endian i64).
pub fn serialize_batch(batch: &TrainingBatch) -> Vec<u8> {
    let input_flat = batch.input_ids.view([-1]);
    let target_flat = batch.target_ids.view([-1]);

    let input_numel = input_flat.numel() as usize;
    let target_numel = target_flat.numel() as usize;

    let mut input_vals = vec![0i64; input_numel];
    input_flat.copy_data(&mut input_vals, input_numel);

    let mut target_vals = vec![0i64; target_numel];
    target_flat.copy_data(&mut target_vals, target_numel);

    let mut bytes = Vec::with_capacity((input_numel + target_numel) * 8);
    for v in &input_vals {
        bytes.extend_from_slice(&v.to_le_bytes());
    }
    for v in &target_vals {
        bytes.extend_from_slice(&v.to_le_bytes());
    }
    bytes
}

/// Generate a synthetic training batch of random token IDs.
///
/// Used as a fallback when real batch data is unavailable.
/// For language modeling: targets could be input shifted by one, but for
/// synthetic data we just generate independent random sequences.
pub fn generate_synthetic_batch(
    batch_size: i64,
    seq_len: i64,
    vocab_size: i64,
    device: Device,
) -> TrainingBatch {
    let input_ids = Tensor::randint(vocab_size, &[batch_size, seq_len], (Kind::Int64, device));
    let target_ids = Tensor::randint(vocab_size, &[batch_size, seq_len], (Kind::Int64, device));
    TrainingBatch {
        input_ids,
        target_ids,
    }
}
