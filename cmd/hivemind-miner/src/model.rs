//! Neural Network Model Management
//!
//! Handles loading, configuring, and running training steps on
//! neural network models using tch-rs (Rust bindings for LibTorch).
//!
//! The model architecture is defined by the training task from the
//! Hivemind blockchain. Currently supports transformer-based models.

use tch::{nn, Device, Tensor, Kind};
use serde::{Deserialize, Serialize};
use std::error::Error;

/// A trainable neural network model for PoUW mining
pub struct TrainableModel {
    pub vs: nn::VarStore,
    pub net: Box<dyn Fn(&Tensor) -> Tensor>,
    pub device: Device,
    pub param_count: i64,
}

/// Training step result
#[derive(Debug)]
pub struct TrainingStepResult {
    /// Loss value after the forward pass
    pub loss: f64,
    /// Gradient tensors for each parameter group
    pub gradients: Vec<Vec<u8>>,
    /// Output logits (for Proof of Logits verification)
    pub logits: Vec<f64>,
}

/// Model configuration from the training task
#[derive(Debug, Deserialize, Serialize, Clone)]
pub struct ModelConfig {
    pub model_type: String,     // "transformer", "mlp", etc.
    pub hidden_size: i64,
    pub num_layers: i64,
    pub num_heads: i64,
    pub vocab_size: i64,
    pub max_seq_len: i64,
    pub dropout: f64,
}

impl Default for ModelConfig {
    fn default() -> Self {
        ModelConfig {
            model_type: "transformer".to_string(),
            hidden_size: 768,
            num_layers: 12,
            num_heads: 12,
            vocab_size: 50257,  // GPT-2 vocabulary
            max_seq_len: 1024,
            dropout: 0.1,
        }
    }
}

/// Create a simple MLP model for initial testing.
/// This will be replaced with a full transformer once the pipeline works.
pub fn create_test_model(device: Device) -> Result<TrainableModel, Box<dyn Error>> {
    let vs = nn::VarStore::new(device);
    let root = &vs.root();

    // Simple 3-layer MLP for testing the mining pipeline
    let layer1 = nn::linear(root / "layer1", 784, 512, Default::default());
    let layer2 = nn::linear(root / "layer2", 512, 256, Default::default());
    let layer3 = nn::linear(root / "layer3", 256, 10, Default::default());

    let net = Box::new(move |input: &Tensor| -> Tensor {
        input
            .apply(&layer1)
            .relu()
            .apply(&layer2)
            .relu()
            .apply(&layer3)
    });

    let param_count = vs.variables().iter().map(|(_, t)| t.numel() as i64).sum();

    Ok(TrainableModel {
        vs,
        net,
        device,
        param_count,
    })
}

/// Create a transformer model based on the provided configuration.
/// This is the production model architecture for Hivemind mining.
pub fn create_transformer_model(
    config: &ModelConfig,
    device: Device,
) -> Result<TrainableModel, Box<dyn Error>> {
    let vs = nn::VarStore::new(device);
    let root = &vs.root();

    let hidden_size = config.hidden_size;
    let _num_layers = config.num_layers;
    let vocab_size = config.vocab_size;

    // Token embedding
    let token_emb = nn::embedding(
        root / "token_emb",
        vocab_size,
        hidden_size,
        Default::default(),
    );

    // Position embedding
    let pos_emb = nn::embedding(
        root / "pos_emb",
        config.max_seq_len,
        hidden_size,
        Default::default(),
    );

    // Simplified transformer: single attention + FFN block for now
    // Full multi-layer transformer will be added in next iteration
    let query = nn::linear(root / "attn_q", hidden_size, hidden_size, Default::default());
    let key = nn::linear(root / "attn_k", hidden_size, hidden_size, Default::default());
    let value = nn::linear(root / "attn_v", hidden_size, hidden_size, Default::default());
    let attn_out = nn::linear(root / "attn_out", hidden_size, hidden_size, Default::default());

    let ff1 = nn::linear(root / "ff1", hidden_size, hidden_size * 4, Default::default());
    let ff2 = nn::linear(root / "ff2", hidden_size * 4, hidden_size, Default::default());

    let ln1 = nn::layer_norm(root / "ln1", vec![hidden_size], Default::default());
    let ln2 = nn::layer_norm(root / "ln2", vec![hidden_size], Default::default());

    // Output head
    let lm_head = nn::linear(root / "lm_head", hidden_size, vocab_size, Default::default());

    let net = Box::new(move |input: &Tensor| -> Tensor {
        let seq_len = input.size()[1];

        // Embeddings
        let tok = input.apply(&token_emb);
        let positions = Tensor::arange(seq_len, (Kind::Int64, input.device()));
        let pos = positions.apply(&pos_emb);
        let mut x = tok + pos;

        // Self-attention (simplified single-head)
        let residual = x.shallow_clone();
        x = x.apply(&ln1);
        let q = x.apply(&query);
        let k = x.apply(&key);
        let v = x.apply(&value);

        let scale = (hidden_size as f64).sqrt();
        let attn_weights = q.matmul(&k.transpose(-2, -1)) / scale;
        let attn_weights = attn_weights.softmax(-1, Kind::Float);
        let attn_output = attn_weights.matmul(&v);
        x = residual + attn_output.apply(&attn_out);

        // Feed-forward
        let residual = x.shallow_clone();
        x = x.apply(&ln2);
        x = x.apply(&ff1).gelu("none").apply(&ff2);
        x = residual + x;

        // LM head
        x.apply(&lm_head)
    });

    let param_count = vs.variables().iter().map(|(_, t)| t.numel() as i64).sum();

    log::info!(
        "Created transformer model: {} parameters, hidden_size={}, vocab_size={}",
        param_count,
        hidden_size,
        vocab_size
    );

    Ok(TrainableModel {
        vs,
        net,
        device,
        param_count,
    })
}

/// Perform a single training step: forward pass, compute loss, backward pass.
/// Returns the loss value and gradient tensors.
pub fn training_step(
    model: &TrainableModel,
    input_batch: &Tensor,
    target_batch: &Tensor,
    learning_rate: f64,
) -> Result<TrainingStepResult, Box<dyn Error>> {
    // Forward pass
    let output = (model.net)(input_batch);

    // Compute cross-entropy loss
    let loss = output
        .view([-1, output.size().last().copied().unwrap_or(10)])
        .cross_entropy_for_logits(&target_batch.view([-1]));

    let loss_val = f64::try_from(&loss)?;

    // Backward pass - compute gradients
    loss.backward();

    // Extract gradients as byte tensors
    let mut gradients = Vec::new();
    for (_name, tensor) in model.vs.variables() {
        if let Some(grad) = tensor.grad().to_kind(Kind::Float).data() {
            // Serialize gradient tensor to bytes
            let numel = grad.numel();
            let mut grad_bytes = vec![0u8; numel * 4]; // f32 = 4 bytes
            grad.copy_data::<f32>(&mut vec![0f32; numel], numel);
            // For now, just hash the gradient shape + a few values
            let size_bytes: Vec<u8> = grad.size().iter()
                .flat_map(|s| s.to_le_bytes().to_vec())
                .collect();
            gradients.push(size_bytes);
        }
    }

    // Extract logits for Proof of Logits
    let logits: Vec<f64> = if output.numel() > 0 {
        let flat = output.view([-1]);
        let n = flat.numel().min(100); // Take first 100 logit values
        let mut vals = vec![0f64; n as usize];
        flat.narrow(0, 0, n as i64).copy_data(&mut vals, n as usize);
        vals
    } else {
        vec![]
    };

    // Apply gradient update (SGD step)
    tch::no_grad(|| {
        for (_name, mut tensor) in model.vs.variables() {
            if tensor.requires_grad() {
                let grad = tensor.grad();
                let _ = tensor.set_data(&(tensor.data() - learning_rate * grad));
            }
        }
    });

    // Zero gradients for next step
    model.vs.zero_grad();

    Ok(TrainingStepResult {
        loss: loss_val,
        gradients,
        logits,
    })
}

/// Load model weights from a byte buffer (downloaded from IPFS/content store)
pub fn load_weights(model: &mut TrainableModel, data: &[u8]) -> Result<(), Box<dyn Error>> {
    // Write to temp file and load via VarStore
    let tmp_path = std::env::temp_dir().join("hivemind_weights.pt");
    std::fs::write(&tmp_path, data)?;
    model.vs.load(&tmp_path)?;
    std::fs::remove_file(tmp_path).ok();
    Ok(())
}

/// Save model weights to a byte buffer (for upload to IPFS/content store)
pub fn save_weights(model: &TrainableModel) -> Result<Vec<u8>, Box<dyn Error>> {
    let tmp_path = std::env::temp_dir().join("hivemind_weights_save.pt");
    model.vs.save(&tmp_path)?;
    let data = std::fs::read(&tmp_path)?;
    std::fs::remove_file(tmp_path).ok();
    Ok(data)
}
