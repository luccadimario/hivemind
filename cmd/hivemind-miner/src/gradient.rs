//! Gradient Hashing and Merkle Tree
//!
//! Implements gradient commitment for Proof of Useful Work.
//! Each gradient tensor is hashed, and the hashes form a Merkle tree.
//! The Merkle root goes into the block header, enabling spot-check verification.

use sha2::{Sha256, Digest};
use serde::{Deserialize, Serialize};

/// Hash a single gradient tensor's bytes using SHA-256
pub fn hash_gradient(tensor_bytes: &[u8]) -> String {
    let mut hasher = Sha256::new();
    hasher.update(tensor_bytes);
    hex::encode(hasher.finalize())
}

/// Hash multiple gradient tensors and return individual hashes
pub fn hash_gradients(tensors: &[Vec<u8>]) -> Vec<String> {
    tensors.iter().map(|t| hash_gradient(t)).collect()
}

/// Compute the gradient commitment hash.
/// commitment = SHA256(prev_block_hash || gradient_root || nonce_bytes)
pub fn compute_commitment(prev_hash: &str, gradient_root: &str, nonce: i64) -> String {
    let mut hasher = Sha256::new();
    hasher.update(prev_hash.as_bytes());
    hasher.update(gradient_root.as_bytes());
    hasher.update(&nonce.to_le_bytes());
    hex::encode(hasher.finalize())
}

/// Check if a hash meets the required difficulty (leading zero bits)
pub fn meets_difficulty(hash: &str, difficulty_bits: u32) -> bool {
    let hash_bytes = match hex::decode(hash) {
        Ok(b) => b,
        Err(_) => return false,
    };

    let full_bytes = (difficulty_bits / 8) as usize;
    let remaining_bits = difficulty_bits % 8;

    // Check full zero bytes
    for i in 0..full_bytes {
        if i >= hash_bytes.len() || hash_bytes[i] != 0 {
            return false;
        }
    }

    // Check remaining bits
    if remaining_bits > 0 && full_bytes < hash_bytes.len() {
        let mask = 0xFF_u8 << (8 - remaining_bits);
        if hash_bytes[full_bytes] & mask != 0 {
            return false;
        }
    }

    true
}

/// A Merkle tree built from gradient hashes
pub struct GradientMerkleTree {
    /// Leaf hashes (one per gradient tensor)
    pub leaves: Vec<String>,
    /// The root hash
    pub root: String,
    /// Internal nodes organized by level
    levels: Vec<Vec<String>>,
}

/// A Merkle proof for a single leaf
#[derive(Debug, Serialize, Deserialize)]
pub struct MerkleProof {
    pub leaf_index: usize,
    pub leaf_hash: String,
    pub siblings: Vec<String>,
    pub directions: Vec<bool>, // true = sibling is on the right
    pub root: String,
}

impl GradientMerkleTree {
    /// Build a Merkle tree from gradient hashes
    pub fn new(gradient_hashes: Vec<String>) -> Self {
        if gradient_hashes.is_empty() {
            return GradientMerkleTree {
                leaves: vec![],
                root: String::new(),
                levels: vec![],
            };
        }

        let mut levels = Vec::new();
        let mut current_level = gradient_hashes.clone();

        // Pad to even
        if current_level.len() % 2 != 0 {
            current_level.push(current_level.last().unwrap().clone());
        }

        levels.push(current_level.clone());

        // Build tree bottom-up
        while current_level.len() > 1 {
            let mut next_level = Vec::new();
            for i in (0..current_level.len()).step_by(2) {
                let left = &current_level[i];
                let right = if i + 1 < current_level.len() {
                    &current_level[i + 1]
                } else {
                    left
                };
                next_level.push(hash_pair(left, right));
            }
            if next_level.len() > 1 && next_level.len() % 2 != 0 {
                next_level.push(next_level.last().unwrap().clone());
            }
            levels.push(next_level.clone());
            current_level = next_level;
        }

        let root = current_level.into_iter().next().unwrap_or_default();

        GradientMerkleTree {
            leaves: gradient_hashes,
            root,
            levels,
        }
    }

    /// Generate a proof that a leaf belongs to this tree
    pub fn generate_proof(&self, leaf_index: usize) -> Option<MerkleProof> {
        if leaf_index >= self.leaves.len() {
            return None;
        }

        let mut siblings = Vec::new();
        let mut directions = Vec::new();
        let mut idx = leaf_index;

        for level in &self.levels[..self.levels.len().saturating_sub(1)] {
            if idx % 2 == 0 {
                // Sibling is to the right
                let sib_idx = idx + 1;
                if sib_idx < level.len() {
                    siblings.push(level[sib_idx].clone());
                    directions.push(true);
                }
            } else {
                // Sibling is to the left
                siblings.push(level[idx - 1].clone());
                directions.push(false);
            }
            idx /= 2;
        }

        Some(MerkleProof {
            leaf_index,
            leaf_hash: self.leaves[leaf_index].clone(),
            siblings,
            directions,
            root: self.root.clone(),
        })
    }
}

/// Verify a Merkle proof
pub fn verify_proof(proof: &MerkleProof) -> bool {
    let mut current = proof.leaf_hash.clone();

    for (i, sibling) in proof.siblings.iter().enumerate() {
        if proof.directions[i] {
            // Sibling is on the right
            current = hash_pair(&current, sibling);
        } else {
            // Sibling is on the left
            current = hash_pair(sibling, &current);
        }
    }

    current == proof.root
}

/// Hash two strings together: SHA256(left || right)
fn hash_pair(left: &str, right: &str) -> String {
    let mut hasher = Sha256::new();
    hasher.update(left.as_bytes());
    hasher.update(right.as_bytes());
    hex::encode(hasher.finalize())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_merkle_tree_basic() {
        let hashes = vec![
            hash_gradient(b"gradient_layer_0"),
            hash_gradient(b"gradient_layer_1"),
            hash_gradient(b"gradient_layer_2"),
            hash_gradient(b"gradient_layer_3"),
        ];

        let tree = GradientMerkleTree::new(hashes);
        assert!(!tree.root.is_empty());

        // Verify all proofs
        for i in 0..4 {
            let proof = tree.generate_proof(i).unwrap();
            assert!(verify_proof(&proof));
        }
    }

    #[test]
    fn test_difficulty_check() {
        // A hash starting with "0000..." should meet difficulty 16 (4 hex digits = 16 bits)
        assert!(meets_difficulty("0000abcdef1234567890", 16));
        assert!(!meets_difficulty("0001abcdef1234567890", 16));
        assert!(meets_difficulty("00abcdef1234567890ab", 8));
    }

    #[test]
    fn test_gradient_commitment() {
        let commitment = compute_commitment(
            "abc123",
            "def456",
            42,
        );
        assert_eq!(commitment.len(), 64); // SHA-256 hex = 64 chars

        // Same inputs = same output (deterministic)
        let commitment2 = compute_commitment("abc123", "def456", 42);
        assert_eq!(commitment, commitment2);

        // Different nonce = different output
        let commitment3 = compute_commitment("abc123", "def456", 43);
        assert_ne!(commitment, commitment3);
    }
}
