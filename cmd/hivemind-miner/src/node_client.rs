//! Node API Client
//!
//! Communicates with the Hivemind Go node via its HTTP REST API
//! to fetch training assignments and submit mined blocks.

use serde::{Deserialize, Serialize};
use std::error::Error;

/// Client for the Hivemind node REST API
pub struct NodeClient {
    base_url: String,
    client: reqwest::blocking::Client,
}

/// Node status response
#[derive(Debug, Deserialize)]
pub struct NodeStatus {
    pub block_height: i64,
    pub peer_count: i32,
    pub mining: bool,
    pub version: String,
    pub latest_hash: String,
}

/// Training assignment from the node
#[derive(Debug, Deserialize, Clone)]
pub struct TrainingAssignment {
    pub model_id: String,
    pub weights_cid: String,
    pub epoch: i64,
    pub batch_index: i64,
    pub batch_cid: String,
    pub hyperparams: TrainingHyperparams,
    pub model_config: String,
}

/// Training hyperparameters
#[derive(Debug, Deserialize, Clone)]
pub struct TrainingHyperparams {
    pub learning_rate: f64,
    pub batch_size: i32,
    pub optimizer: String,
    pub weight_decay: f64,
    pub gradient_clip: f64,
}

/// Block submission for a mined PoUW block
#[derive(Debug, Serialize)]
pub struct BlockSubmission {
    pub miner_address: String,
    pub nonce: i64,
    pub model_id: String,
    pub batch_cid: String,
    pub gradient_root: String,
    pub loss_score: f64,
    pub previous_loss: f64,
    pub weights_cid: String,
    pub previous_weights_cid: String,
    pub epoch: i64,
    pub batch_index: i64,
    pub gradient_count: i32,
    pub logits_hash: String,
    pub training_steps: u64,
}

/// API response wrapper
#[derive(Debug, Deserialize)]
struct ApiResponse<T> {
    success: bool,
    message: String,
    data: Option<T>,
}

/// Assignment response data
#[derive(Debug, Deserialize)]
struct AssignmentData {
    assignment: AssignmentInfo,
    model_id: String,
    weights_cid: String,
    hyperparams: TrainingHyperparams,
    model_config: String,
}

#[derive(Debug, Deserialize)]
struct AssignmentInfo {
    batch_cid: String,
    epoch: i64,
    batch_index: i64,
}

/// Status response data
#[derive(Debug, Deserialize)]
struct StatusData {
    block_height: Option<i64>,
    chain_height: Option<i64>,
    blockchain_height: Option<i64>,
    peer_count: Option<i32>,
    peers: Option<serde_json::Value>,
    is_mining: Option<bool>,
    mining: Option<serde_json::Value>,
    version: Option<String>,
    latest_hash: Option<String>,
    last_block_hash: Option<String>,
}

impl NodeClient {
    /// Create a new node client
    pub fn new(base_url: &str) -> Result<Self, Box<dyn Error>> {
        let client = reqwest::blocking::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()?;

        Ok(NodeClient {
            base_url: base_url.trim_end_matches('/').to_string(),
            client,
        })
    }

    /// Get the node's current status
    pub fn get_status(&self) -> Result<NodeStatus, Box<dyn Error>> {
        let url = format!("{}/status", self.base_url);
        let resp: ApiResponse<StatusData> = self.client.get(&url).send()?.json()?;

        if !resp.success {
            return Err(format!("Node returned error: {}", resp.message).into());
        }

        let data = resp.data.ok_or("No data in status response")?;

        // Parse block height from various possible field names
        let block_height = data.blockchain_height
            .or(data.block_height)
            .or(data.chain_height)
            .unwrap_or(0);

        // Parse peer count - could be a number or an object with "total"
        let peer_count = data.peer_count
            .or_else(|| {
                data.peers.as_ref().and_then(|v| {
                    v.as_i64().map(|n| n as i32)
                        .or_else(|| v.get("total").and_then(|t| t.as_i64()).map(|n| n as i32))
                })
            })
            .unwrap_or(0);

        // Parse mining status from various possible field names
        let mining = data.is_mining
            .or_else(|| {
                data.mining.as_ref().and_then(|v| {
                    v.as_bool()
                        .or_else(|| v.get("active").and_then(|a| a.as_bool()))
                })
            })
            .unwrap_or(false);

        // Parse latest hash
        let latest_hash = data.latest_hash
            .or(data.last_block_hash)
            .unwrap_or_default();

        Ok(NodeStatus {
            block_height,
            peer_count,
            mining,
            version: data.version.unwrap_or_default(),
            latest_hash,
        })
    }

    /// Get the next training assignment for a miner
    pub fn get_training_assignment(
        &self,
        miner_address: &str,
    ) -> Result<TrainingAssignment, Box<dyn Error>> {
        let url = format!(
            "{}/training/assign?miner={}",
            self.base_url, miner_address
        );
        let resp: ApiResponse<AssignmentData> = self.client.post(&url).send()?.json()?;

        if !resp.success {
            return Err(format!("Assignment failed: {}", resp.message).into());
        }

        let data = resp.data.ok_or("No data in assignment response")?;
        Ok(TrainingAssignment {
            model_id: data.model_id,
            weights_cid: data.weights_cid,
            epoch: data.assignment.epoch,
            batch_index: data.assignment.batch_index,
            batch_cid: data.assignment.batch_cid,
            hyperparams: data.hyperparams,
            model_config: data.model_config,
        })
    }

    /// Submit a mined block to the node
    pub fn submit_block(
        &self,
        submission: &BlockSubmission,
    ) -> Result<(), Box<dyn Error>> {
        let url = format!("{}/block/submit-pouw", self.base_url);
        let resp: ApiResponse<serde_json::Value> = self.client
            .post(&url)
            .json(submission)
            .send()?
            .json()?;

        if !resp.success {
            return Err(format!("Block submission failed: {}", resp.message).into());
        }

        Ok(())
    }

    /// Download model weights from the content store
    pub fn get_weights(&self, cid: &str) -> Result<Vec<u8>, Box<dyn Error>> {
        let url = format!("{}/model/weights?cid={}", self.base_url, cid);
        let resp = self.client.get(&url).send()?;

        if !resp.status().is_success() {
            return Err(format!("Failed to download weights: {}", resp.status()).into());
        }

        Ok(resp.bytes()?.to_vec())
    }

    /// Upload model weights to the content store and return the CID
    pub fn upload_weights(&self, weights: &[u8]) -> Result<String, Box<dyn Error>> {
        let url = format!("{}/content/put", self.base_url);
        let resp = self.client
            .post(&url)
            .body(weights.to_vec())
            .send()?;

        if !resp.status().is_success() {
            return Err(format!("Failed to upload weights: {}", resp.status()).into());
        }

        let api_resp: ApiResponse<serde_json::Value> = resp.json()?;
        if !api_resp.success {
            return Err(format!("Weight upload failed: {}", api_resp.message).into());
        }

        let data = api_resp.data.ok_or("No data in upload response")?;
        let cid = data.get("cid")
            .and_then(|v| v.as_str())
            .ok_or("No CID in upload response")?;

        Ok(cid.to_string())
    }

    /// Download a training batch from the content store
    pub fn get_batch(&self, cid: &str) -> Result<Vec<u8>, Box<dyn Error>> {
        let url = format!("{}/content/get?cid={}", self.base_url, cid);
        let resp = self.client.get(&url).send()?;

        if !resp.status().is_success() {
            return Err(format!("Failed to download batch: {}", resp.status()).into());
        }

        Ok(resp.bytes()?.to_vec())
    }
}
