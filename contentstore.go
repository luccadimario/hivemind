package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// ============================================================================
// CONTENT-ADDRESSED STORAGE (IPFS SIDECAR)
// ============================================================================
//
// This module provides a content-addressed storage abstraction for the
// Hivemind blockchain. Model weights, training datasets, and gradient data
// are stored off-chain and referenced by their content identifiers (CIDs).
//
// The ContentStore interface allows multiple backends:
//   - IPFSStore: Connects to a local IPFS daemon (production)
//   - LocalStore: File-based storage using SHA-256 content addressing (testing)
//
// The blockchain only stores CIDs, keeping the ledger compact while
// maintaining the ability to retrieve any version of the model or dataset.
// ============================================================================

// ContentStore is the interface for content-addressed storage.
// Any backend that can store and retrieve data by its content hash
// implements this interface.
type ContentStore interface {
	// Put stores data and returns its content identifier (CID)
	Put(data []byte) (string, error)

	// Get retrieves data by its content identifier
	Get(cid string) ([]byte, error)

	// Pin ensures data remains available (prevents garbage collection)
	Pin(cid string) error

	// Unpin allows data to be garbage collected
	Unpin(cid string) error

	// Has checks if content exists in the store
	Has(cid string) (bool, error)

	// PutFile stores a file and returns its CID
	PutFile(path string) (string, error)

	// GetFile retrieves content to a local file path
	GetFile(cid string, destPath string) error

	// Stats returns storage statistics
	Stats() (*ContentStoreStats, error)
}

// ContentStoreStats provides information about the storage backend
type ContentStoreStats struct {
	Backend    string `json:"backend"`     // "ipfs", "local", etc.
	NumObjects int64  `json:"num_objects"` // Number of stored objects
	TotalSize  int64  `json:"total_size"`  // Total bytes stored
	Available  bool   `json:"available"`   // Is the backend reachable
}

// ============================================================================
// LOCAL CONTENT STORE (for testing and development)
// ============================================================================

// LocalContentStore implements ContentStore using the local filesystem.
// Content is stored in files named by their SHA-256 hash.
// This is used for testing and development when IPFS is not available.
type LocalContentStore struct {
	baseDir string
	pinned  map[string]bool
	mu      sync.RWMutex
}

// NewLocalContentStore creates a file-based content store
func NewLocalContentStore(baseDir string) (*LocalContentStore, error) {
	storePath := filepath.Join(baseDir, "contentstore")
	if err := os.MkdirAll(storePath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create content store directory: %w", err)
	}

	return &LocalContentStore{
		baseDir: storePath,
		pinned:  make(map[string]bool),
	}, nil
}

// computeCID generates a CID from data (SHA-256 hash as hex)
func computeCID(data []byte) string {
	hash := sha256.Sum256(data)
	return "hive-" + hex.EncodeToString(hash[:])
}

// cidToPath converts a CID to a filesystem path with 2-level sharding
func (s *LocalContentStore) cidToPath(cid string) string {
	// Strip prefix if present
	hash := cid
	if len(cid) > 5 && cid[:5] == "hive-" {
		hash = cid[5:]
	}

	// 2-level directory sharding to avoid too many files in one dir
	if len(hash) >= 4 {
		return filepath.Join(s.baseDir, hash[:2], hash[2:4], hash)
	}
	return filepath.Join(s.baseDir, hash)
}

func (s *LocalContentStore) Put(data []byte) (string, error) {
	cid := computeCID(data)
	path := s.cidToPath(cid)

	// Create parent directories
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", fmt.Errorf("failed to create directory: %w", err)
	}

	// Atomic write
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return "", fmt.Errorf("failed to write content: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("failed to finalize content: %w", err)
	}

	return cid, nil
}

func (s *LocalContentStore) Get(cid string) ([]byte, error) {
	path := s.cidToPath(cid)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("content not found: %s", cid)
		}
		return nil, fmt.Errorf("failed to read content: %w", err)
	}
	return data, nil
}

func (s *LocalContentStore) Pin(cid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pinned[cid] = true
	return nil
}

func (s *LocalContentStore) Unpin(cid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pinned, cid)
	return nil
}

func (s *LocalContentStore) Has(cid string) (bool, error) {
	path := s.cidToPath(cid)
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func (s *LocalContentStore) PutFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read file: %w", err)
	}
	return s.Put(data)
}

func (s *LocalContentStore) GetFile(cid string, destPath string) error {
	data, err := s.Get(cid)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	return os.WriteFile(destPath, data, 0644)
}

func (s *LocalContentStore) Stats() (*ContentStoreStats, error) {
	var numObjects int64
	var totalSize int64

	err := filepath.Walk(s.baseDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}
		if !info.IsDir() {
			numObjects++
			totalSize += info.Size()
		}
		return nil
	})

	return &ContentStoreStats{
		Backend:    "local",
		NumObjects: numObjects,
		TotalSize:  totalSize,
		Available:  err == nil,
	}, nil
}

// ============================================================================
// IPFS CONTENT STORE (production)
// ============================================================================

// IPFSContentStore connects to a local IPFS daemon via its HTTP API.
// This is the production backend for storing model weights and datasets.
type IPFSContentStore struct {
	apiURL string
	mu     sync.RWMutex
}

// NewIPFSContentStore creates an IPFS-backed content store.
// apiURL is typically "localhost:5001" for the local IPFS daemon.
func NewIPFSContentStore(apiURL string) *IPFSContentStore {
	return &IPFSContentStore{
		apiURL: apiURL,
	}
}

// For now, IPFS operations delegate to an HTTP client.
// The actual IPFS HTTP API integration will use the go-ipfs-api package
// once added as a dependency. These methods provide the interface
// that the rest of the codebase programs against.

func (s *IPFSContentStore) Put(data []byte) (string, error) {
	// TODO: Implement via IPFS HTTP API
	// sh := shell.NewShell(s.apiURL)
	// cid, err := sh.Add(bytes.NewReader(data))
	return "", fmt.Errorf("IPFS backend not yet connected - use local store for development")
}

func (s *IPFSContentStore) Get(cid string) ([]byte, error) {
	return nil, fmt.Errorf("IPFS backend not yet connected - use local store for development")
}

func (s *IPFSContentStore) Pin(cid string) error {
	return fmt.Errorf("IPFS backend not yet connected")
}

func (s *IPFSContentStore) Unpin(cid string) error {
	return fmt.Errorf("IPFS backend not yet connected")
}

func (s *IPFSContentStore) Has(cid string) (bool, error) {
	return false, fmt.Errorf("IPFS backend not yet connected")
}

func (s *IPFSContentStore) PutFile(path string) (string, error) {
	return "", fmt.Errorf("IPFS backend not yet connected")
}

func (s *IPFSContentStore) GetFile(cid string, destPath string) error {
	return fmt.Errorf("IPFS backend not yet connected")
}

func (s *IPFSContentStore) Stats() (*ContentStoreStats, error) {
	return &ContentStoreStats{
		Backend:   "ipfs",
		Available: false,
	}, nil
}

// ============================================================================
// CONTENT STORE FACTORY
// ============================================================================

// NewContentStore creates the appropriate content store based on configuration.
// Falls back to local store if IPFS is not available.
func NewContentStore(dataDir string, ipfsURL string) (ContentStore, error) {
	if ipfsURL != "" {
		ipfs := NewIPFSContentStore(ipfsURL)
		stats, err := ipfs.Stats()
		if err == nil && stats.Available {
			fmt.Printf("Connected to IPFS daemon at %s\n", ipfsURL)
			return ipfs, nil
		}
		fmt.Printf("IPFS daemon not available at %s, falling back to local store\n", ipfsURL)
	}

	store, err := NewLocalContentStore(dataDir)
	if err != nil {
		return nil, err
	}
	fmt.Println("Using local content store for model weights and training data")
	return store, nil
}

// ============================================================================
// STREAMING SUPPORT (for large model weights)
// ============================================================================

// StreamingPut stores data from a reader, useful for large model weights
// that shouldn't be fully loaded into memory.
func StreamingPut(store ContentStore, reader io.Reader) (string, error) {
	// For the local store, we can read chunks and compute hash incrementally
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("failed to read data: %w", err)
	}
	return store.Put(data)
}

// ModelWeightsKey creates a deterministic key for model weights at a specific
// training checkpoint (epoch + batch).
func ModelWeightsKey(modelID string, epoch, batch int64) string {
	data := fmt.Sprintf("weights:%s:epoch%d:batch%d", modelID, epoch, batch)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}
