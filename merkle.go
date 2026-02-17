package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// ============================================================================
// GRADIENT MERKLE TREE
// ============================================================================
//
// A Merkle tree over gradient tensors enables efficient partial verification.
// Instead of storing/transmitting all gradients, the block stores only the
// Merkle root. Validators can request specific branches to verify individual
// gradient entries without downloading the full gradient set.
//
// For a model with N layers, each layer's gradient tensor is one leaf.
// The tree structure allows O(log N) verification of any single leaf.
// ============================================================================

// MerkleNode represents a node in the gradient Merkle tree
type MerkleNode struct {
	Left  *MerkleNode
	Right *MerkleNode
	Hash  string
}

// MerkleTree represents a complete Merkle tree built from gradient hashes
type MerkleTree struct {
	Root   *MerkleNode
	Leaves []*MerkleNode
}

// MerkleProof is the data needed to verify that a leaf belongs to the tree
type MerkleProof struct {
	// LeafIndex is the index of the leaf being proven
	LeafIndex int `json:"leaf_index"`

	// LeafHash is the hash of the leaf data
	LeafHash string `json:"leaf_hash"`

	// Siblings are the sibling hashes from leaf to root
	Siblings []string `json:"siblings"`

	// Directions indicate whether each sibling is left (false) or right (true)
	Directions []bool `json:"directions"`

	// Root is the expected Merkle root
	Root string `json:"root"`
}

// NewMerkleTree builds a Merkle tree from a list of gradient hashes.
// Each hash represents one gradient tensor (typically one per model layer).
func NewMerkleTree(gradientHashes []string) (*MerkleTree, error) {
	if len(gradientHashes) == 0 {
		return nil, fmt.Errorf("cannot build Merkle tree from empty data")
	}

	// Create leaf nodes
	leaves := make([]*MerkleNode, len(gradientHashes))
	for i, h := range gradientHashes {
		leaves[i] = &MerkleNode{Hash: h}
	}

	// If odd number of leaves, duplicate the last one
	if len(leaves)%2 != 0 {
		leaves = append(leaves, &MerkleNode{Hash: leaves[len(leaves)-1].Hash})
	}

	// Build tree bottom-up
	currentLevel := leaves
	for len(currentLevel) > 1 {
		var nextLevel []*MerkleNode
		for i := 0; i < len(currentLevel); i += 2 {
			left := currentLevel[i]
			right := currentLevel[i+1]
			parent := &MerkleNode{
				Left:  left,
				Right: right,
				Hash:  hashPair(left.Hash, right.Hash),
			}
			nextLevel = append(nextLevel, parent)
		}
		// If odd, duplicate last
		if len(nextLevel) > 1 && len(nextLevel)%2 != 0 {
			last := nextLevel[len(nextLevel)-1]
			nextLevel = append(nextLevel, &MerkleNode{Hash: last.Hash})
		}
		currentLevel = nextLevel
	}

	return &MerkleTree{
		Root:   currentLevel[0],
		Leaves: leaves[:len(gradientHashes)], // Exclude padding
	}, nil
}

// GetRoot returns the hex-encoded root hash
func (mt *MerkleTree) GetRoot() string {
	if mt.Root == nil {
		return ""
	}
	return mt.Root.Hash
}

// GenerateProof creates a Merkle proof for the leaf at the given index.
// This proof can be sent to a validator who can verify a single gradient
// without downloading the entire gradient set.
func (mt *MerkleTree) GenerateProof(leafIndex int) (*MerkleProof, error) {
	if leafIndex < 0 || leafIndex >= len(mt.Leaves) {
		return nil, fmt.Errorf("leaf index %d out of range [0, %d)", leafIndex, len(mt.Leaves))
	}

	proof := &MerkleProof{
		LeafIndex: leafIndex,
		LeafHash:  mt.Leaves[leafIndex].Hash,
		Root:      mt.GetRoot(),
	}

	// Rebuild the tree level by level, collecting siblings
	n := len(mt.Leaves)
	// Pad to even
	hashes := make([]string, n)
	for i, l := range mt.Leaves {
		hashes[i] = l.Hash
	}
	if n%2 != 0 {
		hashes = append(hashes, hashes[n-1])
	}

	idx := leafIndex
	currentLevel := hashes

	for len(currentLevel) > 1 {
		var nextLevel []string

		// Find sibling
		if idx%2 == 0 {
			// Sibling is to the right
			sibIdx := idx + 1
			if sibIdx < len(currentLevel) {
				proof.Siblings = append(proof.Siblings, currentLevel[sibIdx])
				proof.Directions = append(proof.Directions, true) // sibling is right
			}
		} else {
			// Sibling is to the left
			proof.Siblings = append(proof.Siblings, currentLevel[idx-1])
			proof.Directions = append(proof.Directions, false) // sibling is left
		}

		// Build next level
		for i := 0; i < len(currentLevel); i += 2 {
			if i+1 < len(currentLevel) {
				nextLevel = append(nextLevel, hashPair(currentLevel[i], currentLevel[i+1]))
			} else {
				nextLevel = append(nextLevel, currentLevel[i])
			}
		}

		if len(nextLevel) > 1 && len(nextLevel)%2 != 0 {
			nextLevel = append(nextLevel, nextLevel[len(nextLevel)-1])
		}

		idx = idx / 2
		currentLevel = nextLevel
	}

	return proof, nil
}

// VerifyMerkleProof verifies that a leaf hash belongs to a Merkle tree
// with the given root. This is the key operation for spot-check verification:
// a validator can verify a single gradient without downloading all gradients.
func VerifyMerkleProof(proof *MerkleProof) bool {
	if proof == nil || len(proof.Siblings) == 0 {
		return false
	}

	currentHash := proof.LeafHash

	for i, sibling := range proof.Siblings {
		if proof.Directions[i] {
			// Sibling is on the right
			currentHash = hashPair(currentHash, sibling)
		} else {
			// Sibling is on the left
			currentHash = hashPair(sibling, currentHash)
		}
	}

	return currentHash == proof.Root
}

// ============================================================================
// GRADIENT HASHING
// ============================================================================

// HashGradientTensor creates a SHA-256 hash of a gradient tensor's raw bytes.
// This is called by the miner after computing gradients for each layer.
func HashGradientTensor(tensorBytes []byte) string {
	hash := sha256.Sum256(tensorBytes)
	return hex.EncodeToString(hash[:])
}

// HashGradientTensors hashes multiple gradient tensors and returns
// the individual hashes. These become the leaves of the Merkle tree.
func HashGradientTensors(tensors [][]byte) []string {
	hashes := make([]string, len(tensors))
	for i, t := range tensors {
		hashes[i] = HashGradientTensor(t)
	}
	return hashes
}

// BuildGradientMerkleTree creates a Merkle tree from raw gradient tensors.
// Returns the tree (for proof generation) and the root hash (for the block).
func BuildGradientMerkleTree(tensors [][]byte) (*MerkleTree, string, error) {
	hashes := HashGradientTensors(tensors)
	tree, err := NewMerkleTree(hashes)
	if err != nil {
		return nil, "", err
	}
	return tree, tree.GetRoot(), nil
}

// ============================================================================
// HELPERS
// ============================================================================

// hashPair computes SHA256(left || right) for building the Merkle tree
func hashPair(left, right string) string {
	data := left + right
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}
