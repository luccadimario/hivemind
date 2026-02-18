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

/// A single transformer block (pre-norm GPT-2 style)
struct TransformerBlock {
    ln1: nn::LayerNorm,
    ln2: nn::LayerNorm,
    q: nn::Linear,
    k: nn::Linear,
    v: nn::Linear,
    attn_out: nn::Linear,
    ff1: nn::Linear,
    ff2: nn::Linear,
}

/// Create a transformer model based on the provided configuration.
/// Full N-layer GPT-2 architecture with causal multi-head self-attention.
pub fn create_transformer_model(
    config: &ModelConfig,
    device: Device,
) -> Result<TrainableModel, Box<dyn Error>> {
    let vs = nn::VarStore::new(device);
    let root = &vs.root();

    let hidden_size = config.hidden_size;
    let num_layers = config.num_layers;
    let num_heads = config.num_heads;
    let head_dim = hidden_size / num_heads;
    let vocab_size = config.vocab_size;
    let max_seq_len = config.max_seq_len;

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
        max_seq_len,
        hidden_size,
        Default::default(),
    );

    // Build N transformer blocks
    let mut blocks: Vec<TransformerBlock> = Vec::new();
    for i in 0..num_layers {
        let p = &vs.root() / format!("block_{}", i);
        blocks.push(TransformerBlock {
            ln1: nn::layer_norm(&p / "ln1", vec![hidden_size], Default::default()),
            ln2: nn::layer_norm(&p / "ln2", vec![hidden_size], Default::default()),
            q: nn::linear(&p / "q", hidden_size, hidden_size, Default::default()),
            k: nn::linear(&p / "k", hidden_size, hidden_size, Default::default()),
            v: nn::linear(&p / "v", hidden_size, hidden_size, Default::default()),
            attn_out: nn::linear(&p / "attn_out", hidden_size, hidden_size, Default::default()),
            ff1: nn::linear(&p / "ff1", hidden_size, hidden_size * 4, Default::default()),
            ff2: nn::linear(&p / "ff2", hidden_size * 4, hidden_size, Default::default()),
        });
    }

    // Final layer norm
    let final_ln = nn::layer_norm(root / "final_ln", vec![hidden_size], Default::default());

    // LM head
    let lm_head = nn::linear(root / "lm_head", hidden_size, vocab_size, Default::default());

    let net = Box::new(move |input: &Tensor| -> Tensor {
        let batch = input.size()[0];
        let seq_len = input.size()[1];

        // Embeddings
        let tok = input.apply(&token_emb);
        let positions = Tensor::arange(seq_len, (Kind::Int64, input.device()));
        let pos = positions.apply(&pos_emb);
        let mut x = tok + pos;

        // Causal mask: lower-triangular [seq_len, seq_len]
        let mask = Tensor::ones(&[seq_len, seq_len], (Kind::Float, input.device()))
            .tril(0)
            .view([1, 1, seq_len, seq_len]);

        // N transformer blocks
        for block in &blocks {
            // Pre-norm multi-head self-attention
            let residual = x.shallow_clone();
            let normed = x.apply(&block.ln1);
            let q_proj = normed.apply(&block.q)
                .view([batch, seq_len, num_heads, head_dim])
                .permute([0, 2, 1, 3]); // [batch, heads, seq, head_dim]
            let k_proj = normed.apply(&block.k)
                .view([batch, seq_len, num_heads, head_dim])
                .permute([0, 2, 1, 3]);
            let v_proj = normed.apply(&block.v)
                .view([batch, seq_len, num_heads, head_dim])
                .permute([0, 2, 1, 3]);

            let scale = (head_dim as f64).sqrt();
            let attn_scores = q_proj.matmul(&k_proj.transpose(-2, -1)) / scale;
            // Apply causal mask: set future positions to -1e9
            let attn_scores = attn_scores.where_self(&mask.eq(1.0), &Tensor::from(-1e9f64));
            let attn_weights = attn_scores.softmax(-1, Kind::Float);
            let attn_output = attn_weights.matmul(&v_proj)
                .permute([0, 2, 1, 3])  // [batch, seq, heads, head_dim]
                .contiguous()
                .view([batch, seq_len, hidden_size]);
            x = residual + attn_output.apply(&block.attn_out);

            // Pre-norm feed-forward
            let residual = x.shallow_clone();
            let normed = x.apply(&block.ln2);
            x = residual + normed.apply(&block.ff1).gelu("none").apply(&block.ff2);
        }

        // Final layer norm + LM head
        x.apply(&final_ln).apply(&lm_head)
    });

    let param_count = vs.variables().iter().map(|(_, t)| t.numel() as i64).sum();

    log::info!(
        "Created transformer model: {} parameters ({} layers, hidden_size={}, num_heads={}, vocab_size={})",
        param_count,
        num_layers,
        hidden_size,
        num_heads,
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

    // Extract gradients as byte tensors (actual float values, not just shapes)
    let mut gradients = Vec::new();
    for (_name, tensor) in model.vs.variables() {
        let grad = tensor.grad();
        if grad.numel() > 0 {
            let grad = grad.to_kind(Kind::Float).flatten(0, -1);
            let numel = grad.numel();
            let mut float_data = vec![0f32; numel as usize];
            grad.copy_data(&mut float_data, numel as usize);
            let bytes: Vec<u8> = float_data.iter()
                .flat_map(|v| v.to_le_bytes())
                .collect();
            gradients.push(bytes);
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
    for (_name, tensor) in model.vs.variables() {
        let mut grad = tensor.grad();
        if grad.defined() {
            let _ = grad.zero_();
        }
    }

    Ok(TrainingStepResult {
        loss: loss_val,
        gradients,
        logits,
    })
}

/// Genesis weight descriptor — a JSON object with a seed for deterministic init.
/// Used when genesis uploads a JSON descriptor instead of a real .pt checkpoint.
#[derive(Debug, Deserialize)]
struct WeightDescriptor {
    seed: i64,
}

/// Load model weights from a byte buffer (downloaded from IPFS/content store).
///
/// Tries formats in order:
/// 1. PyTorch checkpoint (.pt) — the normal case after first training round
/// 2. JSON weight descriptor — genesis bootstrap, uses seed for deterministic init
pub fn load_weights(model: &mut TrainableModel, data: &[u8]) -> Result<(), Box<dyn Error>> {
    // Try loading as PyTorch checkpoint first
    let tmp_path = std::env::temp_dir().join("hivemind_weights.pt");
    std::fs::write(&tmp_path, data)?;
    if model.vs.load(&tmp_path).is_ok() {
        std::fs::remove_file(&tmp_path).ok();
        log::info!("Loaded weights from PyTorch checkpoint");
        return Ok(());
    }
    std::fs::remove_file(&tmp_path).ok();

    // Try parsing as JSON weight descriptor (genesis bootstrap)
    if let Ok(desc) = serde_json::from_slice::<WeightDescriptor>(data) {
        tch::manual_seed(desc.seed);
        // Re-initialize each tensor in-place with the seeded RNG so all miners
        // starting from genesis get identical random weights.
        let device = model.vs.device();
        tch::no_grad(|| {
            for (_name, mut tensor) in model.vs.variables() {
                let size = tensor.size();
                let fan_in = if size.len() >= 2 { size[1] } else { size[0] };
                let std = (1.0 / fan_in as f64).sqrt();
                let new_data = Tensor::randn(&size, (tensor.kind(), device)) * std;
                let _ = tensor.set_data(&new_data);
            }
        });
        log::info!("Initialized weights from descriptor (seed={})", desc.seed);
        return Ok(());
    }

    Err("Unrecognized weight format: not a valid .pt checkpoint or JSON descriptor".into())
}

/// Save model weights to a byte buffer (for upload to IPFS/content store)
pub fn save_weights(model: &TrainableModel) -> Result<Vec<u8>, Box<dyn Error>> {
    let tmp_path = std::env::temp_dir().join("hivemind_weights_save.pt");
    model.vs.save(&tmp_path)?;
    let data = std::fs::read(&tmp_path)?;
    std::fs::remove_file(tmp_path).ok();
    Ok(data)
}
