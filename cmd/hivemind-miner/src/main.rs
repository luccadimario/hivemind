//! Hivemind Proof-of-Useful-Work Miner
//!
//! This miner replaces traditional SHA-256 hash grinding with neural network
//! training. Instead of finding nonces that produce hashes below a target,
//! the miner performs forward/backward passes (backpropagation) on model
//! batches and commits gradient hashes to the blockchain.
//!
//! Architecture:
//!   1. Fetch training task from Go node API (model, batch, hyperparams)
//!   2. Load model weights from content store (IPFS or local)
//!   3. Run training loop: forward pass -> loss -> backward pass -> gradients
//!   4. Hash gradients into Merkle tree
//!   5. Find nonce where gradient_commitment_hash meets difficulty
//!   6. Submit block with training proof to Go node

mod model;
mod node_client;
mod gradient;
mod mining;
mod dataset;

use clap::Parser;
use log::{info, warn, error};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

/// Hivemind PoUW Miner - Train neural networks to mine blocks
#[derive(Parser, Debug)]
#[command(name = "hivemind-miner")]
#[command(about = "Proof of Useful Work miner for the Hivemind blockchain")]
struct Args {
    /// Node API URL to connect to
    #[arg(short, long, default_value = "http://127.0.0.1:8001")]
    node_url: String,

    /// Miner wallet address for block rewards
    #[arg(short, long)]
    address: String,

    /// Number of training threads (0 = auto-detect)
    #[arg(short, long, default_value = "0")]
    threads: usize,

    /// GPU device index (-1 = CPU only)
    #[arg(short, long, default_value = "0")]
    gpu_device: i32,

    /// Enable verbose logging
    #[arg(short, long)]
    verbose: bool,

    /// Local model weights cache directory
    #[arg(long, default_value = "~/.hivemind/weights")]
    weights_dir: String,
}

fn main() {
    let args = Args::parse();

    // Initialize logging
    if args.verbose {
        env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("debug")).init();
    } else {
        env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();
    }

    print_banner();

    info!("Connecting to node at {}", args.node_url);
    info!("Miner address: {}", args.address);

    // Setup graceful shutdown
    let running = Arc::new(AtomicBool::new(true));
    let r = running.clone();
    ctrlc_handler(r);

    // Initialize node client
    let client = match node_client::NodeClient::new(&args.node_url) {
        Ok(c) => c,
        Err(e) => {
            error!("Failed to connect to node: {}", e);
            std::process::exit(1);
        }
    };

    // Check node status
    match client.get_status() {
        Ok(status) => {
            info!("Node status: height={}, peers={}", status.block_height, status.peer_count);
        }
        Err(e) => {
            error!("Failed to get node status: {}", e);
            std::process::exit(1);
        }
    }

    // Initialize GPU/CPU device
    let device = if args.gpu_device >= 0 {
        info!("Attempting to use GPU device {}", args.gpu_device);
        // tch::Device::Cuda(args.gpu_device as usize)
        // Fallback to CPU for now until CUDA is configured
        info!("GPU support pending LibTorch CUDA setup - using CPU");
        tch::Device::Cpu
    } else {
        info!("Using CPU for training");
        tch::Device::Cpu
    };

    info!("Training device: {:?}", device);

    // Main mining loop
    let mut blocks_mined: u64 = 0;
    let mut total_training_steps: u64 = 0;
    let start_time = Instant::now();

    while running.load(Ordering::Relaxed) {
        // 1. Get training assignment from node
        let assignment = match client.get_training_assignment(&args.address) {
            Ok(a) => a,
            Err(e) => {
                warn!("No training assignment available: {} - retrying in 5s", e);
                std::thread::sleep(Duration::from_secs(5));
                continue;
            }
        };

        info!(
            "Received assignment: model={}, epoch={}, batch={}",
            assignment.model_id, assignment.epoch, assignment.batch_index
        );

        // 2. Run the training mining loop
        match mining::mine_block(
            &client,
            &assignment,
            &args.address,
            device,
            &running,
        ) {
            Ok(result) => {
                blocks_mined += 1;
                total_training_steps += result.training_steps;

                let elapsed = start_time.elapsed();
                let rate = blocks_mined as f64 / elapsed.as_secs_f64() * 3600.0;

                info!(
                    "Block mined! loss={:.6}, steps={}, total_blocks={}, rate={:.1}/hr",
                    result.loss, result.training_steps, blocks_mined, rate
                );
            }
            Err(e) => {
                warn!("Mining attempt failed: {}", e);
                std::thread::sleep(Duration::from_secs(2));
            }
        }
    }

    info!(
        "Miner shutting down. Blocks mined: {}, Training steps: {}",
        blocks_mined, total_training_steps
    );
}

fn print_banner() {
    println!();
    println!("  ██╗  ██╗██╗██╗   ██╗███████╗███╗   ███╗██╗███╗   ██╗██████╗ ");
    println!("  ██║  ██║██║██║   ██║██╔════╝████╗ ████║██║████╗  ██║██╔══██╗");
    println!("  ███████║██║██║   ██║█████╗  ██╔████╔██║██║██╔██╗ ██║██║  ██║");
    println!("  ██╔══██║██║╚██╗ ██╔╝██╔══╝  ██║╚██╔╝██║██║██║╚██╗██║██║  ██║");
    println!("  ██║  ██║██║ ╚████╔╝ ███████╗██║ ╚═╝ ██║██║██║ ╚████║██████╔╝");
    println!("  ╚═╝  ╚═╝╚═╝  ╚═══╝  ╚══════╝╚═╝     ╚═╝╚═╝╚═╝  ╚═══╝╚═════╝ ");
    println!("          PoUW Miner - Training the world's AI");
    println!();
}

fn ctrlc_handler(running: Arc<AtomicBool>) {
    // Note: Using std signal handling instead of ctrlc crate
    // to minimize dependencies. The tokio runtime handles SIGINT.
    std::thread::spawn(move || {
        // Simple signal handling - in production use signal-hook crate
        loop {
            std::thread::sleep(Duration::from_millis(100));
            if !running.load(Ordering::Relaxed) {
                break;
            }
        }
    });
}
