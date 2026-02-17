package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	crand "crypto/rand"
	"encoding/binary"
	"math"
	"math/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// PEER STATE
// ============================================================================

// PeerState represents the connection state of a peer
type PeerState int

const (
	PeerStateDisconnected PeerState = iota
	PeerStateConnecting
	PeerStateConnected
	PeerStateHandshaking
	PeerStateActive
	PeerStateBanned
)

func (s PeerState) String() string {
	switch s {
	case PeerStateDisconnected:
		return "disconnected"
	case PeerStateConnecting:
		return "connecting"
	case PeerStateConnected:
		return "connected"
	case PeerStateHandshaking:
		return "handshaking"
	case PeerStateActive:
		return "active"
	case PeerStateBanned:
		return "banned"
	default:
		return "unknown"
	}
}

// ============================================================================
// PEER CONFIGURATION
// ============================================================================

// PeerConfig holds peer manager configuration
type PeerConfig struct {
	MaxInbound         int           // Maximum inbound connections
	MaxOutbound        int           // Maximum outbound connections
	HandshakeTimeout   time.Duration // Timeout for handshake completion
	PingInterval       time.Duration // Interval between pings
	PingTimeout        time.Duration // Timeout waiting for pong
	ConnectTimeout     time.Duration // Timeout for TCP connection
	BanDuration        time.Duration // How long to ban misbehaving peers
	BanThreshold       int           // Misbehavior score threshold for ban (Bitcoin-style)
	RateLimitThreshold int           // Messages per 10s before spam penalty
	MinPeers           int           // Minimum peers to maintain
	MaxAddrBook        int           // Maximum addresses to store
}

// DefaultPeerConfig returns the default peer configuration
func DefaultPeerConfig() *PeerConfig {
	return &PeerConfig{
		MaxInbound:         32,
		MaxOutbound:        8,
		HandshakeTimeout:   30 * time.Second,
		PingInterval:       2 * time.Minute,
		PingTimeout:        30 * time.Second,
		ConnectTimeout:     10 * time.Second,
		BanDuration:        1 * time.Hour,
		BanThreshold:       100,
		RateLimitThreshold: 1000,
		MinPeers:           3,
		MaxAddrBook:        1000,
	}
}

// Misbehavior penalty points (Bitcoin-style scoring)
const (
	PenaltyInvalidBlock  = 100 // Invalid PoW, hash, difficulty, transactions — instant ban
	PenaltyInvalidTx     = 10  // Invalid transaction relay — 10 strikes = ban
	PenaltyMessageDecode = 1   // Malformed message — 100 strikes = ban
	PenaltySpam          = 100 // Extreme message spam (>1000/10s) — instant ban
)

// ============================================================================
// PEER
// ============================================================================

// Peer represents a connected peer
type Peer struct {
	// Connection info
	Addr       string
	Conn       net.Conn
	State      PeerState
	Inbound    bool   // True if peer connected to us
	ListenPort uint16 // Peer's advertised listening port (from version msg)

	// Handshake data
	Version     uint32
	Services    ServiceFlag
	UserAgent   string
	StartHeight int64
	Nonce       uint64

	// Timestamps
	ConnectedAt   time.Time
	LastSeen      time.Time
	LastPing      time.Time
	LastPong      time.Time

	// Ping tracking
	PingNonce     uint64
	PingPending   bool

	// Statistics
	BytesSent     uint64
	BytesRecv     uint64
	MsgsSent      uint64
	MsgsRecv      uint64

	// Misbehavior scoring (Bitcoin-style) and spam detection
	misbehaviorScore int
	msgWindowStart   time.Time
	msgWindowCount   int

	// Sync state — prevents duplicate sync requests to same peer
	syncInProgress bool

	// State management
	mutex         sync.RWMutex
	sendCh        chan *P2PMessage
	stopCh        chan struct{}
	manager       *PeerManager
}

// AddMisbehavior increases a peer's misbehavior score and bans if threshold exceeded.
// This implements Bitcoin-style graduated penalties instead of blanket rate limiting.
func (p *Peer) AddMisbehavior(points int, reason string) {
	p.mutex.Lock()
	p.misbehaviorScore += points
	score := p.misbehaviorScore
	threshold := p.manager.config.BanThreshold
	p.mutex.Unlock()

	fmt.Printf("Peer %s misbehavior +%d (%s), score: %d/%d\n",
		p.Addr, points, reason, score, threshold)

	if score >= threshold {
		host, _, _ := net.SplitHostPort(p.Addr)
		p.manager.Ban(host, fmt.Sprintf("misbehavior score %d: %s", score, reason))
	}
}

// cryptoRandUint64 generates a cryptographically secure random uint64 (shannon #14)
func cryptoRandUint64() uint64 {
	var buf [8]byte
	if _, err := crand.Read(buf[:]); err != nil {
		// Fallback to math/rand if crypto/rand fails (shouldn't happen)
		return rand.Uint64()
	}
	return binary.LittleEndian.Uint64(buf[:])
}

// NewPeer creates a new peer instance
func NewPeer(addr string, conn net.Conn, inbound bool, manager *PeerManager) *Peer {
	return &Peer{
		Addr:        addr,
		Conn:        conn,
		State:       PeerStateConnected,
		Inbound:     inbound,
		ConnectedAt: time.Now(),
		LastSeen:    time.Now(),
		sendCh:      make(chan *P2PMessage, 100),
		stopCh:      make(chan struct{}),
		manager:     manager,
	}
}

// Start begins the peer's read/write loops
func (p *Peer) Start() {
	go p.readLoop()
	go p.writeLoop()
	go p.pingLoop()
}

// Stop gracefully disconnects the peer
func (p *Peer) Stop() {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.State == PeerStateDisconnected {
		return
	}

	p.State = PeerStateDisconnected
	close(p.stopCh)

	if p.Conn != nil {
		p.Conn.Close()
	}
}

// Send queues a message to be sent to the peer
func (p *Peer) Send(msg *P2PMessage) error {
	p.mutex.RLock()
	if p.State == PeerStateDisconnected {
		p.mutex.RUnlock()
		return fmt.Errorf("peer disconnected")
	}
	p.mutex.RUnlock()

	select {
	case p.sendCh <- msg:
		return nil
	default:
		return fmt.Errorf("send buffer full")
	}
}

// SendMessage creates and sends a typed message
func (p *Peer) SendMessage(msgType MsgType, payload interface{}) error {
	msg, err := NewP2PMessage(msgType, payload)
	if err != nil {
		return err
	}
	return p.Send(msg)
}

// readLoop reads messages from the peer
func (p *Peer) readLoop() {
	defer p.manager.handleDisconnect(p)

	scanner := bufio.NewScanner(p.Conn)
	// Increase buffer size for large messages (blocks with many transactions)
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024) // 10MB max

	for scanner.Scan() {
		select {
		case <-p.stopCh:
			return
		default:
		}

		data := scanner.Bytes()

		msg, err := DecodeMessage(data)
		if err != nil {
			fmt.Printf("Error decoding message from %s: %v\n", p.Addr, err)
			p.AddMisbehavior(PenaltyMessageDecode, "message decode error")
			continue
		}

		p.mutex.Lock()
		now := time.Now()
		p.LastSeen = now
		p.BytesRecv += uint64(len(data))
		p.MsgsRecv++

		// Spam detection — only penalize extreme abuse, not legitimate sync
		if now.Sub(p.msgWindowStart) > 10*time.Second {
			p.msgWindowStart = now
			p.msgWindowCount = 1
		} else {
			p.msgWindowCount++
		}
		isSpamming := p.msgWindowCount > p.manager.config.RateLimitThreshold
		p.mutex.Unlock()

		if isSpamming {
			p.AddMisbehavior(PenaltySpam, fmt.Sprintf("extreme message spam (%d msgs/10s)", p.msgWindowCount))
			return
		}

		p.manager.handleMessage(p, msg)
	}
}

// writeLoop writes messages to the peer
func (p *Peer) writeLoop() {
	for {
		select {
		case <-p.stopCh:
			return
		case msg := <-p.sendCh:
			data, err := EncodeMessage(msg)
			if err != nil {
				fmt.Printf("Error encoding message: %v\n", err)
				continue
			}

			_, err = fmt.Fprintf(p.Conn, "%s\n", data)
			if err != nil {
				fmt.Printf("Error sending to %s: %v\n", p.Addr, err)
				p.Stop()
				return
			}

			p.mutex.Lock()
			p.BytesSent += uint64(len(data))
			p.MsgsSent++
			p.mutex.Unlock()
		}
	}
}

// pingLoop sends periodic pings to check connection health
func (p *Peer) pingLoop() {
	ticker := time.NewTicker(p.manager.config.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.mutex.Lock()
			if p.State != PeerStateActive {
				p.mutex.Unlock()
				continue
			}

			// Check if previous ping timed out
			if p.PingPending && time.Since(p.LastPing) > p.manager.config.PingTimeout {
				p.mutex.Unlock()
				fmt.Printf("Peer %s ping timeout\n", p.Addr)
				p.Stop()
				return
			}

			// Send new ping (use crypto/rand for nonces - shannon #14)
			p.PingNonce = cryptoRandUint64()
			p.PingPending = true
			p.LastPing = time.Now()
			p.mutex.Unlock()

			ping := NewPingMsg(p.PingNonce)
			p.SendMessage(MsgTypePing, ping)
		}
	}
}

// handlePong processes a pong response
func (p *Peer) handlePong(nonce uint64) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.PingPending && p.PingNonce == nonce {
		p.PingPending = false
		p.LastPong = time.Now()
	}
}

// Info returns peer information for display
func (p *Peer) Info() map[string]interface{} {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	return map[string]interface{}{
		"address":      p.Addr,
		"state":        p.State.String(),
		"inbound":      p.Inbound,
		"version":      p.Version,
		"user_agent":   p.UserAgent,
		"start_height": p.StartHeight,
		"connected_at": p.ConnectedAt.Unix(),
		"last_seen":    p.LastSeen.Unix(),
		"bytes_sent":   p.BytesSent,
		"bytes_recv":   p.BytesRecv,
		"msgs_sent":    p.MsgsSent,
		"msgs_recv":    p.MsgsRecv,
	}
}

// ============================================================================
// ADDRESS BOOK ENTRY
// ============================================================================

// AddrBookEntry stores information about a known peer address
type AddrBookEntry struct {
	Addr         *NetAddr
	LastAttempt  time.Time
	LastSuccess  time.Time
	LastVerified time.Time // Last time address was verified reachable
	Attempts     int
	Source       string // Address of peer that told us about this
}

// ============================================================================
// PEER MANAGER
// ============================================================================

// PeerManager manages all peer connections
type PeerManager struct {
	// Configuration
	config    *PeerConfig
	netConfig *NetworkConfig // Protocol v2 network config
	services  ServiceFlag
	localAddr *NetAddr
	nonce     uint64 // Our unique nonce to detect self-connections

	// Peer storage
	peers     map[string]*Peer
	peerMutex sync.RWMutex

	// Address book
	addrBook      map[string]*AddrBookEntry
	addrBookMutex sync.RWMutex

	// Ban list
	banned      map[string]time.Time
	bannedMutex sync.RWMutex

	// Node reference
	node *Node

	// Census manager (protocol v2)
	census *CensusManager

	// PoUW state (protocol v3)
	gradientProofCache map[string]map[int]*GradientProofMsg // blockHash -> leafIdx -> proof
	gradientCacheMutex sync.RWMutex
	latestModelState   *ModelStateMsg
	modelStateMutex    sync.RWMutex
	seenPoUWMessages   map[string]bool // dedup key -> seen
	seenPoUWMutex      sync.RWMutex

	// Seed nodes for fallback reconnection
	seedNodes []string

	// State
	started     bool
	stopCh      chan struct{}
	syncActive  int32 // atomic: 1 if sync in progress, 0 otherwise
}

// NewPeerManager creates a new peer manager
func NewPeerManager(node *Node, config *PeerConfig) *PeerManager {
	if config == nil {
		config = DefaultPeerConfig()
	}
	// Guard against zero values that would cause instant bans
	if config.BanThreshold <= 0 {
		config.BanThreshold = 100
	}
	if config.RateLimitThreshold <= 0 {
		config.RateLimitThreshold = 1000
	}

	return &PeerManager{
		config:             config,
		services:           SFNodeNetwork,
		nonce:              cryptoRandUint64(),
		peers:              make(map[string]*Peer),
		addrBook:           make(map[string]*AddrBookEntry),
		banned:             make(map[string]time.Time),
		node:               node,
		stopCh:             make(chan struct{}),
		gradientProofCache: make(map[string]map[int]*GradientProofMsg),
		seenPoUWMessages:   make(map[string]bool),
	}
}

// Start starts the peer manager
func (pm *PeerManager) Start(localAddr *NetAddr) {
	pm.localAddr = localAddr
	pm.started = true

	go pm.maintainPeers()
	go pm.cleanupBanned()
	go pm.rebroadcastMempool()

	// Protocol v2 goroutines
	gossipInterval := 10 * time.Minute
	if pm.netConfig != nil && pm.netConfig.GossipInterval > 0 {
		gossipInterval = pm.netConfig.GossipInterval
	}
	go pm.activeAddrGossip(gossipInterval)
	go pm.verifyAddresses()

	fmt.Println("Peer manager started")
}

// Stop stops the peer manager and disconnects all peers
func (pm *PeerManager) Stop() {
	close(pm.stopCh)

	pm.peerMutex.Lock()
	for _, peer := range pm.peers {
		peer.Stop()
	}
	pm.peerMutex.Unlock()

	fmt.Println("Peer manager stopped")
}

// ============================================================================
// CONNECTION MANAGEMENT
// ============================================================================

// HandleInbound handles a new inbound connection
func (pm *PeerManager) HandleInbound(conn net.Conn) {
	remoteAddr := conn.RemoteAddr().String()

	// Check if banned
	if pm.IsBanned(remoteAddr) {
		fmt.Printf("Rejected banned peer: %s\n", remoteAddr)
		conn.Close()
		return
	}

	// Check inbound limit
	if pm.InboundCount() >= pm.config.MaxInbound {
		fmt.Printf("Rejecting connection from %s: inbound limit reached\n", remoteAddr)
		conn.Close()
		return
	}

	// Create peer
	peer := NewPeer(remoteAddr, conn, true, pm)

	pm.peerMutex.Lock()
	pm.peers[remoteAddr] = peer
	pm.peerMutex.Unlock()

	fmt.Printf("New inbound peer: %s\n", remoteAddr)

	// Start peer loops
	peer.Start()

	// Wait for version message (they should send first as they connected to us)
	// The handshake will be handled in handleMessage
}

// Connect initiates an outbound connection to a peer
func (pm *PeerManager) Connect(addr string) error {
	// Check if trying to connect to ourselves
	if pm.isOwnAddress(addr) {
		return fmt.Errorf("cannot connect to self")
	}

	// Check if already connected (exact address match)
	if pm.IsConnected(addr) {
		return fmt.Errorf("already connected to %s", addr)
	}

	// Check if already connected by listen port (catches localhost variants)
	host, portStr, err := net.SplitHostPort(addr)
	if err == nil {
		var port uint16
		p, _ := strconv.ParseUint(portStr, 10, 16)
		port = uint16(p)
		if pm.isConnectedByListenPort(host, port) {
			return fmt.Errorf("already connected to peer at port %d", port)
		}
	}

	// Check if banned
	if pm.IsBanned(addr) {
		return fmt.Errorf("peer %s is banned", addr)
	}

	// Check outbound limit
	if pm.OutboundCount() >= pm.config.MaxOutbound {
		return fmt.Errorf("outbound connection limit reached")
	}

	// Connect with timeout
	conn, err := net.DialTimeout("tcp", addr, pm.config.ConnectTimeout)
	if err != nil {
		// Record failed attempt
		pm.recordAttempt(addr, false)
		return fmt.Errorf("failed to connect: %w", err)
	}

	// Create peer
	peer := NewPeer(addr, conn, false, pm)

	pm.peerMutex.Lock()
	pm.peers[addr] = peer
	pm.peerMutex.Unlock()

	fmt.Printf("Connected to peer: %s\n", addr)

	// Start peer loops
	peer.Start()

	// Initiate handshake (we connected, so we send version first)
	pm.sendVersion(peer)

	return nil
}

// Disconnect disconnects a peer by address
func (pm *PeerManager) Disconnect(addr string) {
	pm.peerMutex.Lock()
	peer, exists := pm.peers[addr]
	pm.peerMutex.Unlock()

	if exists {
		peer.Stop()
	}
}

// handleDisconnect cleans up after a peer disconnects
func (pm *PeerManager) handleDisconnect(peer *Peer) {
	pm.peerMutex.Lock()
	delete(pm.peers, peer.Addr)
	pm.peerMutex.Unlock()

	fmt.Printf("Peer disconnected: %s\n", peer.Addr)
}

// ============================================================================
// HANDSHAKE
// ============================================================================

// sendVersion sends our version message to a peer
func (pm *PeerManager) sendVersion(peer *Peer) {
	recvAddr := NewNetAddr("", 0, 0) // We don't know their services yet

	version := NewVersionMsg(
		pm.services,
		recvAddr,
		pm.localAddr,
		pm.node.Blockchain.GetBlockCount(),
		pm.nonce,
	)

	peer.mutex.Lock()
	peer.State = PeerStateHandshaking
	peer.mutex.Unlock()

	peer.SendMessage(MsgTypeVersion, version)
}

// handleVersion processes an incoming version message
func (pm *PeerManager) handleVersion(peer *Peer, msg *VersionMsg) {
	// Check for self-connection
	if msg.Nonce == pm.nonce {
		fmt.Printf("Detected self-connection, disconnecting %s\n", peer.Addr)
		peer.Stop()
		return
	}

	// Reject peers with older protocol versions
	if msg.Version < ProtocolVersion {
		fmt.Printf("Rejecting v%d peer %s (require v%d)\n", msg.Version, peer.Addr, ProtocolVersion)
		reject := NewRejectMsg(MsgTypeVersion, RejectObsolete,
			fmt.Sprintf("protocol version %d too old, need %d", msg.Version, ProtocolVersion), "")
		peer.SendMessage(MsgTypeReject, reject)
		peer.Stop()
		return
	}

	// Store peer info including their advertised listen port
	peer.mutex.Lock()
	peer.Version = msg.Version
	peer.Services = msg.Services
	peer.UserAgent = msg.UserAgent
	peer.StartHeight = msg.StartHeight
	peer.Nonce = msg.Nonce
	if msg.AddrFrom != nil {
		peer.ListenPort = msg.AddrFrom.Port
	}
	wasHandshaking := peer.State == PeerStateHandshaking
	peer.mutex.Unlock()

	fmt.Printf("Received version from %s: %s height=%d\n", peer.Addr, msg.UserAgent, msg.StartHeight)

	// Learn the peer's advertised address for future reconnection/discovery
	if msg.AddrFrom != nil && msg.AddrFrom.Port > 0 {
		host, _, err := net.SplitHostPort(peer.Addr)
		if err == nil {
			// Normalize IPv6 (remove brackets)
			host = strings.TrimPrefix(host, "[")
			host = strings.TrimSuffix(host, "]")

			// Save peer's listening address (for reconnection or peer discovery)
			learnedAddr := NewNetAddr(host, msg.AddrFrom.Port, msg.Services)
			pm.addAddressDirect(learnedAddr, "version")
		}
	}

	// If we're inbound (they connected to us), send our version back
	if peer.Inbound {
		pm.sendVersion(peer)
	}

	// Send version acknowledgment
	peer.SendMessage(MsgTypeVersionAck, NewVersionAckMsg())

	// If we were waiting for their version (outbound), mark handshake as complete
	// The actual activation happens when we receive their verack
	if !wasHandshaking {
		peer.mutex.Lock()
		peer.State = PeerStateHandshaking
		peer.mutex.Unlock()
	}
}

// handleVersionAck processes a version acknowledgment
func (pm *PeerManager) handleVersionAck(peer *Peer) {
	peer.mutex.Lock()
	if peer.State != PeerStateHandshaking {
		peer.mutex.Unlock()
		return
	}
	peer.State = PeerStateActive
	startHeight := peer.StartHeight
	peer.mutex.Unlock()

	fmt.Printf("Handshake complete with %s\n", peer.Addr)

	// Record successful connection
	pm.recordAttempt(peer.Addr, true)

	// Request addresses from this peer
	peer.SendMessage(MsgTypeGetAddr, NewGetAddrMsg())

	// Send them our known addresses
	addrs := pm.GetAddresses(MaxAddrPerMessage)
	if len(addrs) > 0 {
		peer.SendMessage(MsgTypeAddr, NewAddrMsg(addrs))
	}

	// Incremental sync: request headers if peer has more blocks
	ourHeight := pm.node.Blockchain.GetBlockCount()
	if startHeight > ourHeight {
		fmt.Printf("Peer %s has longer chain (%d vs %d), starting incremental sync...\n",
			peer.Addr, startHeight, ourHeight)
		pm.startIncrementalSync(peer)
	}

	// Also sync mempool
	peer.SendMessage(MsgTypeMempool, NewMempoolMsg())

	// If we have more blocks, let the peer know via headers
	if ourHeight > startHeight {
		fmt.Printf("We have more blocks than %s (%d vs %d), they will sync from us\n",
			peer.Addr, ourHeight, startHeight)
	}

	// Request cached census announcements
	peer.SendMessage(MsgTypeGetNodeAnnounce, NewGetNodeAnnounceMsg())
}

// ============================================================================
// MESSAGE HANDLING
// ============================================================================

// handleMessage processes an incoming message from a peer
func (pm *PeerManager) handleMessage(peer *Peer, msg *P2PMessage) {
	// Version and VerAck can be processed without completed handshake
	switch msg.Type {
	case MsgTypeVersion:
		var version VersionMsg
		if err := msg.Decode(&version); err != nil {
			fmt.Printf("Error decoding version: %v\n", err)
			return
		}
		pm.handleVersion(peer, &version)
		return

	case MsgTypeVersionAck:
		pm.handleVersionAck(peer)
		return
	}

	// All other messages require completed handshake
	peer.mutex.RLock()
	state := peer.State
	peer.mutex.RUnlock()

	if state != PeerStateActive {
		fmt.Printf("Ignoring %s from %s: handshake not complete\n", msg.Type, peer.Addr)
		return
	}

	// Dispatch to appropriate handler
	switch msg.Type {
	case MsgTypePing:
		var ping PingMsg
		if err := msg.Decode(&ping); err == nil {
			peer.SendMessage(MsgTypePong, NewPongMsg(ping.Nonce))
		} else {
			fmt.Printf("Error decoding ping from %s: %v\n", peer.Addr, err)
		}

	case MsgTypePong:
		var pong PongMsg
		if err := msg.Decode(&pong); err == nil {
			peer.handlePong(pong.Nonce)
		} else {
			fmt.Printf("Error decoding pong from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeAddr:
		var addr AddrMsg
		if err := msg.Decode(&addr); err == nil {
			pm.handleAddr(peer, &addr)
		} else {
			fmt.Printf("Error decoding addr from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetAddr:
		addrs := pm.GetAddresses(MaxAddrPerMessage)
		peer.SendMessage(MsgTypeAddr, NewAddrMsg(addrs))

	case MsgTypeInv:
		var inv InvMsg
		if err := msg.Decode(&inv); err == nil {
			pm.handleInv(peer, &inv)
		} else {
			fmt.Printf("Error decoding inv from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetData:
		var getData GetDataMsg
		if err := msg.Decode(&getData); err == nil {
			pm.handleGetData(peer, &getData)
		} else {
			fmt.Printf("Error decoding getdata from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeTx:
		var tx TxMsg
		if err := msg.Decode(&tx); err == nil {
			pm.handleTx(peer, &tx)
		} else {
			fmt.Printf("Error decoding tx from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeBlock:
		var block BlockMsg
		if err := msg.Decode(&block); err == nil {
			pm.handleBlock(peer, &block)
		} else {
			fmt.Printf("Error decoding block from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeMempool:
		pm.handleMempool(peer)

	case MsgTypeReject:
		var reject RejectMsg
		if err := msg.Decode(&reject); err == nil {
			fmt.Printf("Peer %s rejected %s: %s (%s)\n", peer.Addr, reject.Message, reject.Reason, reject.Code)
		} else {
			fmt.Printf("Error decoding reject from %s: %v\n", peer.Addr, err)
		}

	// Protocol v2: incremental sync
	case MsgTypeGetHeaders:
		var gh GetHeadersMsg
		if err := msg.Decode(&gh); err == nil {
			pm.handleGetHeaders(peer, &gh)
		} else {
			fmt.Printf("Error decoding getheaders from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeHeaders:
		var h HeadersMsg
		if err := msg.Decode(&h); err == nil {
			pm.handleHeaders(peer, &h)
		} else {
			fmt.Printf("Error decoding headers from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetBlocks:
		var gb GetBlocksMsg
		if err := msg.Decode(&gb); err == nil {
			pm.handleGetBlocks(peer, &gb)
		} else {
			fmt.Printf("Error decoding getblocks from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeBlocks:
		var b BlocksMsg
		if err := msg.Decode(&b); err == nil {
			pm.handleBlocks(peer, &b)
		} else {
			fmt.Printf("Error decoding blocks from %s: %v\n", peer.Addr, err)
		}

	// Protocol v2: census
	case MsgTypeNodeAnnounce:
		var ann NodeAnnounceMsg
		if err := msg.Decode(&ann); err == nil {
			pm.handleNodeAnnounce(peer, &ann)
		} else {
			fmt.Printf("Error decoding nodeannounce from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetNodeAnnounce:
		pm.handleGetNodeAnnounce(peer)

	// Protocol v3: PoUW messages
	case MsgTypeTrainingTask:
		var tt TrainingTaskMsg
		if err := msg.Decode(&tt); err == nil {
			pm.handleTrainingTask(peer, &tt)
		} else {
			fmt.Printf("Error decoding trainingtask from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetTrainingTask:
		var gtt GetTrainingTaskMsg
		if err := msg.Decode(&gtt); err == nil {
			pm.handleGetTrainingTask(peer, &gtt)
		} else {
			fmt.Printf("Error decoding gettrainingtask from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGradientProof:
		var gp GradientProofMsg
		if err := msg.Decode(&gp); err == nil {
			pm.handleGradientProof(peer, &gp)
		} else {
			fmt.Printf("Error decoding gradientproof from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetGradientProof:
		var ggp GetGradientProofMsg
		if err := msg.Decode(&ggp); err == nil {
			pm.handleGetGradientProof(peer, &ggp)
		} else {
			fmt.Printf("Error decoding getgradientproof from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeModelState:
		var ms ModelStateMsg
		if err := msg.Decode(&ms); err == nil {
			pm.handleModelState(peer, &ms)
		} else {
			fmt.Printf("Error decoding modelstate from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeGetModelState:
		var gms GetModelStateMsg
		if err := msg.Decode(&gms); err == nil {
			pm.handleGetModelState(peer, &gms)
		} else {
			fmt.Printf("Error decoding getmodelstate from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeSpotCheckRequest:
		var scr SpotCheckRequestMsg
		if err := msg.Decode(&scr); err == nil {
			pm.handleSpotCheckRequest(peer, &scr)
		} else {
			fmt.Printf("Error decoding spotcheckreq from %s: %v\n", peer.Addr, err)
		}

	case MsgTypeSpotCheckResult:
		var scres SpotCheckResultMsg
		if err := msg.Decode(&scres); err == nil {
			pm.handleSpotCheckResult(peer, &scres)
		} else {
			fmt.Printf("Error decoding spotcheckresult from %s: %v\n", peer.Addr, err)
		}

	default:
		fmt.Printf("Unknown message type %s from %s\n", msg.Type, peer.Addr)
	}
}

// handleAddr processes received addresses
func (pm *PeerManager) handleAddr(peer *Peer, msg *AddrMsg) {
	count := 0
	for _, addr := range msg.Addresses {
		if pm.AddAddress(addr, peer.Addr) {
			count++
		}
	}
	if count > 0 {
		fmt.Printf("Added %d addresses from %s\n", count, peer.Addr)
	}
}

// handleInv processes inventory announcements
func (pm *PeerManager) handleInv(peer *Peer, msg *InvMsg) {
	// Build list of items we need
	var needed []*InvVector

	for _, inv := range msg.Inventory {
		switch inv.Type {
		case InvTypeTx:
			// Check if we already have this transaction
			if !pm.node.Blockchain.HasTransaction(inv.Hash) {
				needed = append(needed, inv)
			}
		case InvTypeBlock:
			// Check if we already have this block
			if !pm.node.Blockchain.HasBlock(inv.Hash) {
				needed = append(needed, inv)
			}
		}
	}

	// Request needed items
	if len(needed) > 0 {
		peer.SendMessage(MsgTypeGetData, NewGetDataMsg(needed))
	}
}

// handleGetData processes requests for specific data
func (pm *PeerManager) handleGetData(peer *Peer, msg *GetDataMsg) {
	for _, inv := range msg.Inventory {
		switch inv.Type {
		case InvTypeTx:
			tx := pm.node.Blockchain.GetTransaction(inv.Hash)
			if tx != nil {
				peer.SendMessage(MsgTypeTx, NewTxMsg(tx))
			}
		case InvTypeBlock:
			block := pm.node.Blockchain.GetBlock(inv.Hash)
			if block != nil {
				peer.SendMessage(MsgTypeBlock, NewBlockMsg(block))
			}
		}
	}
}

// handleTx processes a received transaction
func (pm *PeerManager) handleTx(peer *Peer, msg *TxMsg) {
	if msg.Transaction == nil {
		return
	}

	added, err := pm.node.Blockchain.AddTransactionIfNew(msg.Transaction)
	if err != nil {
		// Send reject message
		reject := NewRejectMsg(MsgTypeTx, RejectInvalid, err.Error(), msg.Transaction.Signature)
		peer.SendMessage(MsgTypeReject, reject)
		peer.AddMisbehavior(PenaltyInvalidTx, "invalid transaction: "+err.Error())
		return
	}

	if added {
		fmt.Printf("Received transaction from %s\n", peer.Addr)
		// Announce to other peers
		pm.BroadcastInv([]*InvVector{NewInvVector(InvTypeTx, msg.Transaction.Signature)}, peer.Addr)
	}
}

// handleBlock processes a received block
func (pm *PeerManager) handleBlock(peer *Peer, msg *BlockMsg) {
	if msg.Block == nil {
		return
	}

	err := pm.node.AddBlock(msg.Block, peer.Addr)
	if err != nil {
		if blockErr, ok := err.(*BlockError); ok && blockErr.Penalty > 0 {
			peer.AddMisbehavior(blockErr.Penalty, blockErr.Reason)
		}
		return
	}

	// Announce to other peers if accepted
	pm.BroadcastInv([]*InvVector{NewInvVector(InvTypeBlock, msg.Block.Hash)}, peer.Addr)
}

// handleMempool responds with our mempool contents
func (pm *PeerManager) handleMempool(peer *Peer) {
	txs := pm.node.Blockchain.GetPendingTransactions()

	if len(txs) == 0 {
		return
	}

	// Send inventory of all mempool transactions
	var inv []*InvVector
	for _, tx := range txs {
		inv = append(inv, NewInvVector(InvTypeTx, tx.Signature))
	}

	peer.SendMessage(MsgTypeInv, NewInvMsg(inv))
}

// ============================================================================
// PROTOCOL V2: INCREMENTAL SYNC
// ============================================================================

// startIncrementalSync begins syncing by requesting headers from our tip.
// Deduplicates: only one sync in flight per peer at a time.
func (pm *PeerManager) startIncrementalSync(peer *Peer) {
	peer.mutex.Lock()
	if peer.syncInProgress {
		peer.mutex.Unlock()
		return
	}
	peer.syncInProgress = true
	peer.mutex.Unlock()

	ourHeight := pm.node.Blockchain.GetBlockCount()
	// Request headers from our height onwards (let the peer decide the upper bound)
	peer.SendMessage(MsgTypeGetHeaders, NewGetHeadersMsg(ourHeight, 0))
}

// handleGetHeaders responds with block headers for the requested range.
func (pm *PeerManager) handleGetHeaders(peer *Peer, msg *GetHeadersMsg) {
	chainLen := pm.node.Blockchain.GetBlockCount()

	start := msg.StartHeight
	if start < 0 {
		start = 0
	}
	if start >= chainLen {
		peer.SendMessage(MsgTypeHeaders, NewHeadersMsg(nil))
		return
	}

	stop := msg.StopHeight
	if stop <= 0 || stop > chainLen {
		stop = chainLen
	}

	// Limit to 2000 headers per response
	const maxHeaders int64 = 2000
	if stop-start > maxHeaders {
		stop = start + maxHeaders
	}

	headers := pm.node.Blockchain.GetHeaderRange(start, stop)
	peer.SendMessage(MsgTypeHeaders, NewHeadersMsg(headers))
}

// handleHeaders processes received headers and requests full blocks.
func (pm *PeerManager) handleHeaders(peer *Peer, msg *HeadersMsg) {
	if len(msg.Headers) == 0 {
		return
	}

	ourHeight := pm.node.Blockchain.GetBlockCount()

	// Find the range of blocks we need
	var needStart, needStop int64
	needStart = -1

	for _, hdr := range msg.Headers {
		// We need blocks beyond our chain
		if hdr.Index >= ourHeight {
			if needStart < 0 {
				needStart = hdr.Index
			}
			needStop = hdr.Index + 1
		}
	}

	if needStart < 0 {
		// No new blocks — sync done, clear flag
		peer.mutex.Lock()
		peer.syncInProgress = false
		peer.mutex.Unlock()
		return
	}

	// Only request blocks that connect to our chain tip
	if needStart != ourHeight {
		fmt.Printf("[!] Peer %s has gap: we need block %d but first available is %d — peer chain may be incomplete\n",
			peer.Addr, ourHeight, needStart)
		return
	}

	// Request full blocks in batches of 500
	const maxBlocksPerRequest = 500
	batchStop := needStop
	if batchStop-needStart > maxBlocksPerRequest {
		batchStop = needStart + maxBlocksPerRequest
	}

	fmt.Printf("Requesting blocks %d-%d from %s\n", needStart, batchStop-1, peer.Addr)
	peer.SendMessage(MsgTypeGetBlocks, NewGetBlocksMsg(needStart, batchStop))
}

// handleGetBlocks responds with full blocks for the requested range.
func (pm *PeerManager) handleGetBlocks(peer *Peer, msg *GetBlocksMsg) {
	chainLen := pm.node.Blockchain.GetBlockCount()

	start := msg.StartHeight
	if start < 0 {
		start = 0
	}
	if start >= chainLen {
		peer.SendMessage(MsgTypeBlocks, NewBlocksMsg(nil))
		return
	}

	stop := msg.StopHeight
	if stop <= 0 || stop > chainLen {
		stop = chainLen
	}

	// Limit to 500 blocks per response
	const maxBlocks int64 = 500
	if stop-start > maxBlocks {
		stop = start + maxBlocks
	}

	result := pm.node.Blockchain.GetBlockRange(start, stop)
	peer.SendMessage(MsgTypeBlocks, NewBlocksMsg(result))
}

// handleBlocks processes received blocks and requests more if needed.
// Validates and inserts blocks directly instead of delegating to handleBlockMessage,
// which avoids triggering requestChainSync per failed block (sync amplification).
// Supports chain reorganization when peers have a heavier fork.
func (pm *PeerManager) handleBlocks(peer *Peer, msg *BlocksMsg) {
	if len(msg.Blocks) == 0 {
		// Empty response — sync done, clear flag
		peer.mutex.Lock()
		peer.syncInProgress = false
		peer.mutex.Unlock()
		return
	}

	fmt.Printf("Received %d blocks from %s (range %d-%d)\n",
		len(msg.Blocks), peer.Addr, msg.Blocks[0].Index, msg.Blocks[len(msg.Blocks)-1].Index)

	bc := pm.node.Blockchain
	bc.mutex.Lock()

	if len(bc.Blocks) == 0 {
		bc.mutex.Unlock()
		return
	}

	added := 0
	needsReorg := false

	for _, block := range msg.Blocks {
		if block == nil {
			continue
		}

		lastBlock := bc.Blocks[len(bc.Blocks)-1]

		// Skip blocks we already have
		if block.Index <= lastBlock.Index {
			continue
		}

		// Block must connect to our chain tip
		if block.PreviousHash != lastBlock.Hash {
			fmt.Printf("Batch block #%d doesn't connect (expected prev %s, got %s) - fork detected\n",
				block.Index, lastBlock.Hash[:16], block.PreviousHash[:16])
			needsReorg = true
			break
		}

		// Validate difficulty
		// During sync, difficulty mismatch indicates a fork (different LWMA window),
		// NOT a malicious peer. Only penalize if block doesn't meet its OWN PoW target.
		expectedBits := bc.GetCurrentDifficultyBitsLocked()
		blockBits := block.DifficultyBits
		if blockBits == 0 {
			blockBits = hexDigitsToDifficultyBits(block.Difficulty)
		}

		// Check block meets its own stated difficulty (actual PoW cheating = ban)
		if !meetsDifficultyBits(block.Hash, blockBits) {
			fmt.Printf("Batch block #%d does not meet its own difficulty target (%d bits) - stopping batch\n", block.Index, blockBits)
			peer.AddMisbehavior(PenaltyInvalidBlock, fmt.Sprintf("batch block #%d bad PoW", block.Index))
			break
		}

		// Difficulty mismatch with our expectation = fork, not cheating
		if blockBits != expectedBits {
			fmt.Printf("Batch block #%d difficulty mismatch (block: %d bits, expected: %d bits) - fork detected\n",
				block.Index, blockBits, expectedBits)
			needsReorg = true
			break
		}

		// Validate timestamp
		now := time.Now().Unix()
		if block.Timestamp > now+2*60*60 {
			fmt.Printf("Batch block #%d timestamp too far in future - stopping batch\n", block.Index)
			peer.AddMisbehavior(PenaltyInvalidBlock, fmt.Sprintf("batch block #%d future timestamp", block.Index))
			break
		}
		if block.Timestamp < lastBlock.Timestamp {
			fmt.Printf("Batch block #%d timestamp before previous block - stopping batch\n", block.Index)
			peer.AddMisbehavior(PenaltyInvalidBlock, fmt.Sprintf("batch block #%d timestamp before prev", block.Index))
			break
		}

		// Verify hash
		if block.Hash != block.CalculateHash() {
			fmt.Printf("Batch block #%d has invalid hash - stopping batch\n", block.Index)
			peer.AddMisbehavior(PenaltyInvalidBlock, fmt.Sprintf("batch block #%d invalid hash", block.Index))
			break
		}

		// Validate transactions
		if err := bc.ValidateBlockTransactions(block, bc.Blocks); err != nil {
			fmt.Printf("Batch block #%d has invalid transactions: %v - stopping batch\n", block.Index, err)
			peer.AddMisbehavior(PenaltyInvalidBlock, fmt.Sprintf("batch block #%d invalid txs", block.Index))
			break
		}

		if err := bc.AppendBlock(block); err != nil {
			fmt.Printf("ERROR: %v — stopping batch\n", err)
			break
		}
		added++
	}

	bc.mutex.Unlock()

	if added > 0 {
		fmt.Printf("Added %d blocks from batch (chain height: %d)\n", added, bc.GetBlockCount())
	}

	// Handle fork: find common ancestor and attempt reorg
	if needsReorg && len(msg.Blocks) > 0 {
		pm.attemptReorg(peer, msg.Blocks)
		return
	}

	// Clear sync flag so next round can proceed
	peer.mutex.Lock()
	peer.syncInProgress = false
	peer.mutex.Unlock()

	// Only request more blocks if we actually made progress (avoid infinite loop on fork)
	if added > 0 {
		peer.mutex.RLock()
		peerHeight := peer.StartHeight
		peer.mutex.RUnlock()

		ourHeight := bc.GetBlockCount()
		if ourHeight < peerHeight {
			fmt.Printf("Need more blocks from %s (our: %d, peer: %d)\n", peer.Addr, ourHeight, peerHeight)
			pm.startIncrementalSync(peer)
		} else {
			fmt.Printf("Incremental sync complete with %s at height %d\n", peer.Addr, ourHeight)
		}
	}
}

// attemptReorg handles a chain fork by finding the common ancestor and switching
// to the peer's chain if it has more cumulative proof-of-work.
// It requests blocks going back from the fork detection point to find where chains diverge.
func (pm *PeerManager) attemptReorg(peer *Peer, peerBlocks []*Block) {
	if len(peerBlocks) == 0 {
		return
	}

	bc := pm.node.Blockchain
	bc.mutex.Lock()

	// Find the fork point: walk backwards through our chain to find a block
	// whose hash matches the first peer block's PreviousHash.
	// The peer's block N has PreviousHash pointing to their block N-1.
	// If we have a block with that same hash, that's the common ancestor.
	forkIdx := int64(-1)

	// Also check if ANY peer block's PreviousHash matches a block we have
	// (the peer batch might include the fork point itself)
	for _, pb := range peerBlocks {
		if pb == nil {
			continue
		}
		for i := int64(len(bc.Blocks)) - 1; i >= 0 && i >= int64(len(bc.Blocks))-500; i-- {
			if bc.Blocks[i].Hash == pb.PreviousHash {
				forkIdx = i
				break
			}
		}
		if forkIdx >= 0 {
			// Trim peerBlocks to start from the block after forkIdx
			trimmed := make([]*Block, 0, len(peerBlocks))
			for _, b := range peerBlocks {
				if b != nil && b.Index > forkIdx {
					trimmed = append(trimmed, b)
				}
			}
			peerBlocks = trimmed
			break
		}
	}

	if forkIdx < 0 {
		// Can't find common ancestor in current batch — request older blocks
		// Ask for blocks starting further back to find the fork point
		ourHeight := int64(len(bc.Blocks))
		searchFrom := ourHeight - 100
		if searchFrom < 0 {
			searchFrom = 0
		}
		bc.mutex.Unlock()

		fmt.Printf("[reorg] Fork detected but common ancestor not in batch — requesting blocks from %d to find fork point\n",
			searchFrom)

		// Clear sync flag and request blocks from further back
		peer.mutex.Lock()
		peer.syncInProgress = false
		peer.mutex.Unlock()

		peer.SendMessage(MsgTypeGetBlocks, NewGetBlocksMsg(searchFrom, ourHeight+500))
		return
	}

	if len(peerBlocks) == 0 {
		bc.mutex.Unlock()
		peer.mutex.Lock()
		peer.syncInProgress = false
		peer.mutex.Unlock()
		return
	}

	fmt.Printf("[reorg] Fork detected at block #%d (our height: %d, peer provides %d blocks from #%d)\n",
		forkIdx, len(bc.Blocks)-1, len(peerBlocks), peerBlocks[0].Index)

	// Compare cumulative work: our chain from fork+1 to tip vs peer's blocks
	ourWork := float64(0)
	for i := forkIdx + 1; i < int64(len(bc.Blocks)); i++ {
		bits := bc.Blocks[i].getEffectiveDifficultyBits()
		ourWork += math.Pow(2, float64(bits))
	}

	peerWork := float64(0)
	for _, b := range peerBlocks {
		bits := b.getEffectiveDifficultyBits()
		peerWork += math.Pow(2, float64(bits))
	}

	fmt.Printf("[reorg] Our work from fork: %.0f (%d blocks), peer work: %.0f (%d blocks)\n",
		ourWork, int64(len(bc.Blocks))-forkIdx-1, peerWork, len(peerBlocks))

	if peerWork <= ourWork {
		fmt.Printf("[reorg] Our chain is heavier — keeping current chain\n")
		bc.mutex.Unlock()
		peer.mutex.Lock()
		peer.syncInProgress = false
		peer.mutex.Unlock()
		return
	}

	// Peer's chain is heavier — validate all peer blocks before switching
	fmt.Printf("[reorg] Peer chain is heavier — validating %d blocks for reorg...\n", len(peerBlocks))

	// Build a temporary chain: our chain up to fork point + peer blocks
	tempChain := make([]*Block, forkIdx+1, forkIdx+1+int64(len(peerBlocks)))
	copy(tempChain, bc.Blocks[:forkIdx+1])

	for _, block := range peerBlocks {
		if block == nil {
			continue
		}

		lastBlock := tempChain[len(tempChain)-1]

		// Must connect
		if block.PreviousHash != lastBlock.Hash {
			fmt.Printf("[reorg] Peer block #%d doesn't connect in reorg chain — aborting\n", block.Index)
			peer.AddMisbehavior(PenaltyInvalidBlock, "reorg blocks don't connect")
			bc.mutex.Unlock()
			peer.mutex.Lock()
			peer.syncInProgress = false
			peer.mutex.Unlock()
			return
		}

		// Verify hash
		if block.Hash != block.CalculateHash() {
			fmt.Printf("[reorg] Peer block #%d has invalid hash — aborting reorg\n", block.Index)
			peer.AddMisbehavior(PenaltyInvalidBlock, "reorg block invalid hash")
			bc.mutex.Unlock()
			peer.mutex.Lock()
			peer.syncInProgress = false
			peer.mutex.Unlock()
			return
		}

		// Verify proof-of-work: block hash must actually meet its stated difficulty
		// Without this, an attacker could claim high difficulty without doing the work
		blockBits := block.getEffectiveDifficultyBits()
		if blockBits > 0 && !meetsDifficultyBits(block.Hash, blockBits) {
			fmt.Printf("[reorg] Peer block #%d claims %d bits but hash doesn't meet it — aborting reorg\n",
				block.Index, blockBits)
			peer.AddMisbehavior(PenaltyInvalidBlock, "reorg block PoW doesn't meet stated difficulty")
			bc.mutex.Unlock()
			peer.mutex.Lock()
			peer.syncInProgress = false
			peer.mutex.Unlock()
			return
		}

		// Validate transactions against the temporary chain
		if err := bc.ValidateBlockTransactions(block, tempChain); err != nil {
			fmt.Printf("[reorg] Peer block #%d has invalid transactions: %v — aborting reorg\n", block.Index, err)
			peer.AddMisbehavior(PenaltyInvalidBlock, "reorg block invalid txs")
			bc.mutex.Unlock()
			peer.mutex.Lock()
			peer.syncInProgress = false
			peer.mutex.Unlock()
			return
		}

		tempChain = append(tempChain, block)
	}

	// All validated — apply the reorg
	reorgDepth := int64(len(bc.Blocks)) - forkIdx - 1
	fmt.Printf("[reorg] Reorganizing chain: removing %d blocks, adding %d blocks (fork at #%d)\n",
		reorgDepth, len(peerBlocks), forkIdx)

	// Replace our chain
	bc.Blocks = tempChain

	// Persist: save new blocks and remove orphaned files
	bc.persistChainFrom(int(forkIdx + 1))

	// Recalculate difficulty for the new chain tip
	bc.recalcDifficultyFromChain()

	newHeight := int64(len(bc.Blocks))
	fmt.Printf("[reorg] Reorg complete. New chain height: %d\n", newHeight-1)

	bc.mutex.Unlock()

	// Clear sync flag and continue syncing if needed
	peer.mutex.Lock()
	peer.syncInProgress = false
	peer.mutex.Unlock()

	peer.mutex.RLock()
	peerHeight := peer.StartHeight
	peer.mutex.RUnlock()

	if newHeight < peerHeight {
		fmt.Printf("Need more blocks from %s after reorg (our: %d, peer: %d)\n", peer.Addr, newHeight, peerHeight)
		go pm.startIncrementalSync(peer)
	}
}

// ============================================================================
// PROTOCOL V2: CENSUS FORWARDING
// ============================================================================

// handleNodeAnnounce validates and forwards a census announcement.
func (pm *PeerManager) handleNodeAnnounce(peer *Peer, ann *NodeAnnounceMsg) {
	if pm.census == nil {
		return
	}

	shouldForward := pm.census.ProcessAnnouncement(ann)
	if !shouldForward {
		return
	}

	// Forward to up to 3 random peers with TTL-1
	forwarded := *ann
	forwarded.TTL--
	if forwarded.TTL <= 0 {
		return
	}

	peers := pm.GetActivePeers()
	count := 0
	for _, p := range peers {
		if p.Addr == peer.Addr {
			continue
		}
		p.SendMessage(MsgTypeNodeAnnounce, &forwarded)
		count++
		if count >= 3 {
			break
		}
	}
}

// handleGetNodeAnnounce sends all cached announcements to the peer.
func (pm *PeerManager) handleGetNodeAnnounce(peer *Peer) {
	if pm.census == nil {
		return
	}

	announcements := pm.census.GetAllAnnouncements()
	for _, ann := range announcements {
		peer.SendMessage(MsgTypeNodeAnnounce, ann)
	}
}

// ============================================================================
// PROTOCOL V3: PoUW MESSAGE HANDLERS
// ============================================================================

// handleTrainingTask processes a training task broadcast from a peer.
// Deduplicates by task ID and gossips to 3 random PoUW peers.
func (pm *PeerManager) handleTrainingTask(peer *Peer, msg *TrainingTaskMsg) {
	if msg.Task == nil {
		return
	}

	dedupKey := "task:" + msg.Task.ID
	pm.seenPoUWMutex.Lock()
	if pm.seenPoUWMessages[dedupKey] {
		pm.seenPoUWMutex.Unlock()
		return
	}
	pm.seenPoUWMessages[dedupKey] = true
	pm.seenPoUWMutex.Unlock()

	fmt.Printf("Received training task %s from %s\n", msg.Task.ID, peer.Addr)

	// If our node has no active task, adopt this one
	if pm.node != nil && pm.node.TrainingManager != nil {
		if pm.node.TrainingManager.GetActiveTask() == nil {
			pm.node.TrainingManager.mu.Lock()
			pm.node.TrainingManager.activeTask = msg.Task
			pm.node.TrainingManager.mu.Unlock()
			fmt.Printf("Adopted training task %s from peer\n", msg.Task.ID)
		}
	}

	// Gossip to 3 random PoUW peers
	pm.gossipToPoUWPeers(MsgTypeTrainingTask, msg, peer.Addr, 3)
}

// handleGetTrainingTask responds with the current active training task.
func (pm *PeerManager) handleGetTrainingTask(peer *Peer, msg *GetTrainingTaskMsg) {
	if pm.node == nil || pm.node.TrainingManager == nil {
		return
	}

	task := pm.node.TrainingManager.GetActiveTask()
	if task == nil {
		return
	}

	peer.SendMessage(MsgTypeTrainingTask, &TrainingTaskMsg{Task: task})
}

// handleGradientProof stores a gradient proof in the local cache.
func (pm *PeerManager) handleGradientProof(peer *Peer, msg *GradientProofMsg) {
	if msg.Proof == nil || msg.BlockHash == "" {
		return
	}

	pm.gradientCacheMutex.Lock()
	defer pm.gradientCacheMutex.Unlock()

	// Cap cache at 100 blocks — evict oldest if needed
	if len(pm.gradientProofCache) >= 100 {
		// Evict one arbitrary entry
		for k := range pm.gradientProofCache {
			delete(pm.gradientProofCache, k)
			break
		}
	}

	if pm.gradientProofCache[msg.BlockHash] == nil {
		pm.gradientProofCache[msg.BlockHash] = make(map[int]*GradientProofMsg)
	}
	pm.gradientProofCache[msg.BlockHash][msg.Proof.LeafIndex] = msg
}

// handleGetGradientProof looks up a cached gradient proof and returns it.
func (pm *PeerManager) handleGetGradientProof(peer *Peer, msg *GetGradientProofMsg) {
	pm.gradientCacheMutex.RLock()
	defer pm.gradientCacheMutex.RUnlock()

	blockProofs, ok := pm.gradientProofCache[msg.BlockHash]
	if !ok {
		peer.SendMessage(MsgTypeReject, NewRejectMsg(
			MsgTypeGetGradientProof, RejectInvalid, "no gradient proofs for block", msg.BlockHash,
		))
		return
	}

	proof, ok := blockProofs[msg.LeafIndex]
	if !ok {
		peer.SendMessage(MsgTypeReject, NewRejectMsg(
			MsgTypeGetGradientProof, RejectInvalid, "gradient proof not found for leaf index", msg.BlockHash,
		))
		return
	}

	peer.SendMessage(MsgTypeGradientProof, proof)
}

// handleModelState processes a model state broadcast from a peer.
// Deduplicates by modelID:weightsCID and updates local state if newer.
func (pm *PeerManager) handleModelState(peer *Peer, msg *ModelStateMsg) {
	dedupKey := fmt.Sprintf("model:%s:%s", msg.ModelID, msg.WeightsCID)
	pm.seenPoUWMutex.Lock()
	if pm.seenPoUWMessages[dedupKey] {
		pm.seenPoUWMutex.Unlock()
		return
	}
	pm.seenPoUWMessages[dedupKey] = true
	pm.seenPoUWMutex.Unlock()

	pm.modelStateMutex.Lock()
	if pm.latestModelState == nil || msg.BlockHeight > pm.latestModelState.BlockHeight {
		pm.latestModelState = msg
	}
	pm.modelStateMutex.Unlock()

	fmt.Printf("Received model state update: model=%s, height=%d, loss=%.6f from %s\n",
		msg.ModelID, msg.BlockHeight, msg.LossScore, peer.Addr)

	// Gossip to 3 random PoUW peers
	pm.gossipToPoUWPeers(MsgTypeModelState, msg, peer.Addr, 3)
}

// handleGetModelState responds with the current model state.
func (pm *PeerManager) handleGetModelState(peer *Peer, msg *GetModelStateMsg) {
	// Try to build from TrainingManager state first
	if pm.node != nil && pm.node.TrainingManager != nil {
		status := pm.node.TrainingManager.GetTrainingStatus()
		if status.HasActiveTask {
			peer.SendMessage(MsgTypeModelState, &ModelStateMsg{
				ModelID:     status.ActiveTask.Model.ID,
				WeightsCID:  status.LatestWeightsCID,
				Epoch:       status.ActiveTask.CurrentEpoch,
				BatchIndex:  status.ActiveTask.CurrentBatch,
				LossScore:   status.LatestLoss,
				BlockHeight: status.TotalBlocks,
			})
			return
		}
	}

	// Fall back to cached state from peers
	pm.modelStateMutex.RLock()
	defer pm.modelStateMutex.RUnlock()
	if pm.latestModelState != nil {
		peer.SendMessage(MsgTypeModelState, pm.latestModelState)
	}
}

// handleSpotCheckRequest processes a spot-check request from a validator.
// Launches a goroutine to verify the gradient proof asynchronously.
func (pm *PeerManager) handleSpotCheckRequest(peer *Peer, msg *SpotCheckRequestMsg) {
	if msg.BlockHash == "" || len(msg.Indices) == 0 {
		return
	}

	// Cap indices to prevent abuse
	if len(msg.Indices) > 10 {
		return
	}

	go func() {
		// Look up the gradient proofs from cache
		pm.gradientCacheMutex.RLock()
		blockProofs, ok := pm.gradientProofCache[msg.BlockHash]
		pm.gradientCacheMutex.RUnlock()

		passed := true
		checked := 0
		failed := 0

		if ok {
			for _, idx := range msg.Indices {
				proof, exists := blockProofs[idx]
				if !exists {
					continue
				}
				checked++
				if proof.Proof != nil && !VerifyMerkleProof(proof.Proof) {
					failed++
					passed = false
				}
			}
		}

		result := &SpotCheckResultMsg{
			BlockHash:     msg.BlockHash,
			ValidatorAddr: msg.ValidatorAddr,
			Result: &SpotCheckResult{
				Passed:         passed,
				SamplesChecked: checked,
				SamplesFailed:  failed,
			},
		}
		peer.SendMessage(MsgTypeSpotCheckResult, result)
	}()
}

// handleSpotCheckResult logs and stores the result of a spot check.
func (pm *PeerManager) handleSpotCheckResult(peer *Peer, msg *SpotCheckResultMsg) {
	if msg.Result == nil {
		return
	}

	status := "PASS"
	if !msg.Result.Passed {
		status = "FAIL"
	}
	fmt.Printf("Spot check result for block %s from %s: %s (checked=%d, failed=%d)\n",
		msg.BlockHash, peer.Addr, status, msg.Result.SamplesChecked, msg.Result.SamplesFailed)
}

// gossipToPoUWPeers sends a message to up to n random PoUW-capable peers.
func (pm *PeerManager) gossipToPoUWPeers(msgType MsgType, payload interface{}, exceptAddr string, n int) {
	peers := pm.GetActivePeers()
	count := 0
	for _, p := range peers {
		if p.Addr == exceptAddr {
			continue
		}
		// Prefer peers with PoUW service flag, but send to any if few PoUW peers
		if p.Services&SFNodePoUW == 0 && count < n {
			continue
		}
		p.SendMessage(msgType, payload)
		count++
		if count >= n {
			return
		}
	}
	// If we didn't reach n PoUW peers, fill from remaining active peers
	if count < n {
		for _, p := range peers {
			if p.Addr == exceptAddr {
				continue
			}
			if p.Services&SFNodePoUW != 0 {
				continue // Already sent
			}
			p.SendMessage(msgType, payload)
			count++
			if count >= n {
				return
			}
		}
	}
}

// BroadcastTrainingTask sends a training task to all PoUW peers.
func (pm *PeerManager) BroadcastTrainingTask(task *TrainingTask) {
	if task == nil {
		return
	}
	msg := &TrainingTaskMsg{Task: task}
	for _, peer := range pm.GetActivePeers() {
		if peer.Services&SFNodePoUW != 0 {
			peer.SendMessage(MsgTypeTrainingTask, msg)
		}
	}
}

// BroadcastModelState sends a model state update to all PoUW peers.
func (pm *PeerManager) BroadcastModelState(state *ModelStateMsg) {
	if state == nil {
		return
	}
	for _, peer := range pm.GetActivePeers() {
		if peer.Services&SFNodePoUW != 0 {
			peer.SendMessage(MsgTypeModelState, state)
		}
	}
}

// ============================================================================
// PROTOCOL V2: ACTIVE ADDR GOSSIP
// ============================================================================

// activeAddrGossip periodically sends verified addresses to all peers.
func (pm *PeerManager) activeAddrGossip(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			addrs := pm.GetVerifiedAddresses(MaxAddrPerMessage)
			if len(addrs) == 0 {
				continue
			}
			pm.Broadcast(MsgTypeAddr, NewAddrMsg(addrs))
		}
	}
}

// GetVerifiedAddresses returns addresses verified within the TTL window.
func (pm *PeerManager) GetVerifiedAddresses(max int) []*NetAddr {
	pm.addrBookMutex.RLock()
	defer pm.addrBookMutex.RUnlock()

	ttl := 4 * time.Hour
	if pm.netConfig != nil && pm.netConfig.AddrTTL > 0 {
		ttl = pm.netConfig.AddrTTL
	}
	cutoff := time.Now().Add(-ttl)

	var addrs []*NetAddr
	for _, entry := range pm.addrBook {
		if isLocalAddress(entry.Addr.IP) {
			continue
		}
		// Only include addresses verified recently
		if !entry.LastVerified.IsZero() && entry.LastVerified.After(cutoff) {
			addrs = append(addrs, entry.Addr)
			if len(addrs) >= max {
				break
			}
		}
	}
	return addrs
}

// verifyAddresses periodically TCP-probes random addresses to verify reachability.
func (pm *PeerManager) verifyAddresses() {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			pm.verifyRandomAddresses(10)
		}
	}
}

// verifyRandomAddresses probes up to n random addresses.
func (pm *PeerManager) verifyRandomAddresses(n int) {
	pm.addrBookMutex.RLock()
	var candidates []string
	for key, entry := range pm.addrBook {
		if isLocalAddress(entry.Addr.IP) {
			continue
		}
		candidates = append(candidates, key)
	}
	pm.addrBookMutex.RUnlock()

	// Shuffle
	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})

	if len(candidates) > n {
		candidates = candidates[:n]
	}

	for _, addr := range candidates {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			conn.Close()
			pm.addrBookMutex.Lock()
			if entry, ok := pm.addrBook[addr]; ok {
				entry.LastVerified = time.Now()
			}
			pm.addrBookMutex.Unlock()
		}
	}
}

// ============================================================================
// PROTOCOL V2: SUBNET DIVERSITY
// ============================================================================

// getSubnet extracts the /16 prefix for IPv4 addresses.
func getSubnet(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return fmt.Sprintf("%d.%d", v4[0], v4[1])
	}
	// IPv6: use first 4 bytes
	return parsed.String()[:9]
}

// ============================================================================
// ADDRESS BOOK
// ============================================================================

// AddAddress adds an address to the address book (filters localhost for gossip)
func (pm *PeerManager) AddAddress(addr *NetAddr, source string) bool {
	// Filter localhost addresses - they're not useful from gossip
	if isLocalAddress(addr.IP) {
		return false
	}
	return pm.addAddressDirect(addr, source)
}

// addAddressDirect adds an address without localhost filtering
// Used for addresses learned directly from peer connections
func (pm *PeerManager) addAddressDirect(addr *NetAddr, source string) bool {
	key := addr.Address()

	// Don't add our own address (check multiple formats)
	if pm.isOwnAddress(key) {
		return false
	}

	// Don't add if already connected
	if pm.IsConnected(key) {
		return false
	}

	pm.addrBookMutex.Lock()
	defer pm.addrBookMutex.Unlock()

	// Check limit
	if len(pm.addrBook) >= pm.config.MaxAddrBook {
		// Could implement smarter eviction here
		return false
	}

	// Add or update
	if existing, exists := pm.addrBook[key]; exists {
		// Update timestamp if newer
		if addr.Timestamp > existing.Addr.Timestamp {
			existing.Addr = addr
		}
		return false
	}

	pm.addrBook[key] = &AddrBookEntry{
		Addr:   addr,
		Source: source,
	}

	return true
}

// GetAddresses returns known addresses for sharing
func (pm *PeerManager) GetAddresses(max int) []*NetAddr {
	pm.addrBookMutex.RLock()
	defer pm.addrBookMutex.RUnlock()

	var addrs []*NetAddr

	// Include connected peers (but not localhost addresses)
	pm.peerMutex.RLock()
	for addr, peer := range pm.peers {
		if peer.State == PeerStateActive {
			host, port, _ := net.SplitHostPort(addr)

			// Skip localhost addresses - they're not useful to share
			if isLocalAddress(host) {
				continue
			}

			var portNum uint16
			p, _ := strconv.ParseUint(port, 10, 16)
		portNum = uint16(p)
			addrs = append(addrs, NewNetAddr(host, portNum, peer.Services))
		}
		if len(addrs) >= max {
			pm.peerMutex.RUnlock()
			return addrs
		}
	}
	pm.peerMutex.RUnlock()

	// Add from address book (skip localhost)
	for _, entry := range pm.addrBook {
		if !isLocalAddress(entry.Addr.IP) {
			addrs = append(addrs, entry.Addr)
			if len(addrs) >= max {
				break
			}
		}
	}

	return addrs
}

// isLocalAddress checks if an address is a localhost/local address
func isLocalAddress(host string) bool {
	localHosts := []string{
		"localhost",
		"127.0.0.1",
		"::1",
		"0.0.0.0",
		"",
	}

	for _, lh := range localHosts {
		if host == lh {
			return true
		}
	}

	return false
}

// recordAttempt records a connection attempt
func (pm *PeerManager) recordAttempt(addr string, success bool) {
	pm.addrBookMutex.Lock()
	defer pm.addrBookMutex.Unlock()

	entry, exists := pm.addrBook[addr]
	if !exists {
		return
	}

	entry.LastAttempt = time.Now()
	entry.Attempts++

	if success {
		entry.LastSuccess = time.Now()
	}
}

// ============================================================================
// BAN LIST
// ============================================================================

// Ban adds a peer to the ban list
func (pm *PeerManager) Ban(addr string, reason string) {
	pm.bannedMutex.Lock()
	pm.banned[addr] = time.Now().Add(pm.config.BanDuration)
	pm.bannedMutex.Unlock()

	fmt.Printf("Banned peer %s: %s\n", addr, reason)

	// Disconnect if connected
	pm.Disconnect(addr)
}

// Unban removes a peer from the ban list
func (pm *PeerManager) Unban(addr string) {
	pm.bannedMutex.Lock()
	delete(pm.banned, addr)
	pm.bannedMutex.Unlock()
}

// IsBanned checks if a peer is banned
func (pm *PeerManager) IsBanned(addr string) bool {
	pm.bannedMutex.RLock()
	expiry, exists := pm.banned[addr]
	pm.bannedMutex.RUnlock()

	if !exists {
		return false
	}

	return time.Now().Before(expiry)
}

// cleanupBanned periodically removes expired bans
func (pm *PeerManager) cleanupBanned() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			pm.bannedMutex.Lock()
			now := time.Now()
			for addr, expiry := range pm.banned {
				if now.After(expiry) {
					delete(pm.banned, addr)
				}
			}
			pm.bannedMutex.Unlock()
		}
	}
}

// ============================================================================
// PEER QUERIES
// ============================================================================

// IsConnected checks if we're connected to an address
func (pm *PeerManager) IsConnected(addr string) bool {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()
	_, exists := pm.peers[addr]
	return exists
}

// isConnectedByListenPort checks if we're already connected to a peer
// that advertises the given host and listen port. This catches duplicate
// connections where the address strings differ (e.g., localhost vs [::1]).
func (pm *PeerManager) isConnectedByListenPort(host string, port uint16) bool {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()

	// Normalize host
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")

	for _, peer := range pm.peers {
		if peer.ListenPort == port && peer.ListenPort > 0 {
			// Same listen port - check if same host (for localhost testing)
			peerHost, _, err := net.SplitHostPort(peer.Addr)
			if err == nil {
				peerHost = strings.TrimPrefix(peerHost, "[")
				peerHost = strings.TrimSuffix(peerHost, "]")

				// If both are localhost variants, consider them the same peer
				if isLocalAddress(host) && isLocalAddress(peerHost) {
					return true
				}
				// If IPs match exactly
				if host == peerHost {
					return true
				}
			}
		}
	}
	return false
}

// PeerCount returns the total number of connected peers
func (pm *PeerManager) PeerCount() int {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()
	return len(pm.peers)
}

// InboundCount returns the number of inbound peers
func (pm *PeerManager) InboundCount() int {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()

	count := 0
	for _, peer := range pm.peers {
		if peer.Inbound {
			count++
		}
	}
	return count
}

// OutboundCount returns the number of outbound peers
func (pm *PeerManager) OutboundCount() int {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()

	count := 0
	for _, peer := range pm.peers {
		if !peer.Inbound {
			count++
		}
	}
	return count
}

// GetPeers returns info about all connected peers
func (pm *PeerManager) GetPeers() []map[string]interface{} {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()

	var peers []map[string]interface{}
	for _, peer := range pm.peers {
		peers = append(peers, peer.Info())
	}
	return peers
}

// GetActivePeers returns all active peers
func (pm *PeerManager) GetActivePeers() []*Peer {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()

	var peers []*Peer
	for _, peer := range pm.peers {
		peer.mutex.RLock()
		active := peer.State == PeerStateActive
		peer.mutex.RUnlock()

		if active {
			peers = append(peers, peer)
		}
	}
	return peers
}

// ============================================================================
// BROADCASTING
// ============================================================================

// Broadcast sends a message to all active peers
func (pm *PeerManager) Broadcast(msgType MsgType, payload interface{}) {
	msg, err := NewP2PMessage(msgType, payload)
	if err != nil {
		fmt.Printf("Error creating broadcast message: %v\n", err)
		return
	}

	for _, peer := range pm.GetActivePeers() {
		peer.Send(msg)
	}
}

// BroadcastExcept sends a message to all active peers except one
func (pm *PeerManager) BroadcastExcept(msgType MsgType, payload interface{}, except string) {
	msg, err := NewP2PMessage(msgType, payload)
	if err != nil {
		fmt.Printf("Error creating broadcast message: %v\n", err)
		return
	}

	for _, peer := range pm.GetActivePeers() {
		if peer.Addr != except {
			peer.Send(msg)
		}
	}
}

// BroadcastInv announces inventory to all peers except the source
func (pm *PeerManager) BroadcastInv(inv []*InvVector, except string) {
	if len(inv) == 0 {
		return
	}
	pm.BroadcastExcept(MsgTypeInv, NewInvMsg(inv), except)
}

// BroadcastTransaction broadcasts a new transaction
func (pm *PeerManager) BroadcastTransaction(tx *Transaction) {
	pm.Broadcast(MsgTypeTx, NewTxMsg(tx))
}

// BroadcastBlock broadcasts a new block
func (pm *PeerManager) BroadcastBlock(block *Block) {
	pm.Broadcast(MsgTypeBlock, NewBlockMsg(block))
}

// requestChainSync requests incremental sync from a peer (protocol v2).
func (pm *PeerManager) requestChainSync(peer *Peer) {
	ourHeight := pm.node.Blockchain.GetBlockCount()
	fmt.Printf("Requesting incremental sync from %s (our height: %d)\n", peer.Addr, ourHeight)
	pm.startIncrementalSync(peer)
}

// GetPeerByAddr returns a connected peer by address, or nil if not found
func (pm *PeerManager) GetPeerByAddr(addr string) *Peer {
	pm.peerMutex.RLock()
	defer pm.peerMutex.RUnlock()
	for _, peer := range pm.peers {
		if peer.Addr == addr {
			return peer
		}
	}
	return nil
}

// ============================================================================
// PEER MAINTENANCE
// ============================================================================

// maintainPeers ensures we have enough peer connections
func (pm *PeerManager) maintainPeers() {
	// Initial quick check after 5 seconds
	time.Sleep(5 * time.Second)
	pm.checkAndConnectPeers()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			pm.checkAndConnectPeers()
		}
	}
}

// checkAndConnectPeers checks if we need more peers and tries to connect
func (pm *PeerManager) checkAndConnectPeers() {
	outbound := pm.OutboundCount()
	needed := pm.config.MinPeers - outbound

	if needed > 0 {
		fmt.Printf("Need %d more outbound peers (have %d)\n", needed, outbound)
		pm.connectToNewPeers(needed)

		// If we still don't have enough peers, fall back to seed nodes
		outbound = pm.OutboundCount()
		if outbound < pm.config.MinPeers && len(pm.seedNodes) > 0 {
			fmt.Println("Address book exhausted, falling back to seed nodes...")
			for _, seed := range pm.seedNodes {
				if pm.IsConnected(seed) {
					continue
				}
				if err := pm.Connect(seed); err == nil {
					fmt.Printf("Reconnected to seed node: %s\n", seed)
				}
			}
		}
	}
}

// connectToNewPeers attempts to connect to new peers from address book.
// Prefers candidates from underrepresented subnets for diversity.
func (pm *PeerManager) connectToNewPeers(count int) {
	pm.addrBookMutex.RLock()
	var candidates []*AddrBookEntry

	for _, entry := range pm.addrBook {
		addr := entry.Addr.Address()

		// Skip our own address
		if pm.isOwnAddress(addr) {
			continue
		}

		// Skip if connected or recently attempted
		if pm.IsConnected(addr) {
			continue
		}
		if time.Since(entry.LastAttempt) < 5*time.Minute {
			continue
		}
		candidates = append(candidates, entry)
	}
	pm.addrBookMutex.RUnlock()

	// Count existing subnet distribution
	subnetCount := make(map[string]int)
	for _, peer := range pm.GetActivePeers() {
		host, _, err := net.SplitHostPort(peer.Addr)
		if err == nil {
			subnetCount[getSubnet(host)]++
		}
	}

	// Sort candidates: prefer underrepresented subnets, then shuffle within tiers
	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})

	// Stable partition: underrepresented subnets first
	prioritized := make([]*AddrBookEntry, 0, len(candidates))
	rest := make([]*AddrBookEntry, 0, len(candidates))
	for _, entry := range candidates {
		subnet := getSubnet(entry.Addr.IP)
		if subnetCount[subnet] == 0 {
			prioritized = append(prioritized, entry)
		} else {
			rest = append(rest, entry)
		}
	}
	candidates = append(prioritized, rest...)

	connected := 0
	for _, entry := range candidates {
		if connected >= count {
			break
		}

		addr := entry.Addr.Address()
		if err := pm.Connect(addr); err == nil {
			connected++
		}
	}
}

// rebroadcastMempool periodically re-announces mempool transactions to all peers.
// This ensures transactions propagate even if peers connected before the tx was submitted.
func (pm *PeerManager) rebroadcastMempool() {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			return
		case <-ticker.C:
			if pm.node == nil || pm.node.Blockchain == nil {
				continue
			}

			txs := pm.node.Blockchain.GetPendingTransactions()
			if len(txs) == 0 {
				continue
			}

			// Build inventory list of all mempool transactions
			var inv []*InvVector
			for _, tx := range txs {
				inv = append(inv, NewInvVector(InvTypeTx, tx.Signature))
			}

			// Broadcast inventory to all peers
			pm.BroadcastInv(inv, "")
			fmt.Printf("Rebroadcast %d mempool transactions to peers\n", len(txs))
		}
	}
}

// AddSeedNode adds a seed node address
func (pm *PeerManager) AddSeedNode(addr string) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return
	}

	var portNum uint16
	p, _ := strconv.ParseUint(port, 10, 16)
	portNum = uint16(p)

	netAddr := NewNetAddr(host, portNum, SFNodeNetwork)
	pm.AddAddress(netAddr, "seed")
}

// isOwnAddress checks if an address is our own node (various formats)
func (pm *PeerManager) isOwnAddress(addr string) bool {
	if pm.localAddr == nil {
		return false
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}

	localPort := fmt.Sprintf("%d", pm.localAddr.Port)
	if port != localPort {
		return false
	}

	// Normalize IPv6 (remove brackets if present)
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")

	// Check various localhost formats
	localHosts := []string{
		"localhost",
		"127.0.0.1",
		"::1",
		"0.0.0.0",
		"",
	}

	for _, lh := range localHosts {
		if host == lh {
			return true
		}
	}

	// Check if it matches our configured local address
	if pm.localAddr.IP != "" && host == pm.localAddr.IP {
		return true
	}

	return false
}

// ============================================================================
// PEER DATABASE PERSISTENCE
// ============================================================================

// PeerDatabase is the serializable format for peers.dat
type PeerDatabase struct {
	Version   int                      `json:"version"`
	Timestamp int64                    `json:"timestamp"`
	Peers     []*PeerDatabaseEntry     `json:"peers"`
	Banned    map[string]int64         `json:"banned"` // addr -> ban expiry
}

// PeerDatabaseEntry is a single entry in the peer database
type PeerDatabaseEntry struct {
	IP          string  `json:"ip"`
	Port        uint16  `json:"port"`
	Services    uint64  `json:"services"`
	LastSeen    int64   `json:"last_seen"`
	LastAttempt int64   `json:"last_attempt"`
	LastSuccess int64   `json:"last_success"`
	Attempts    int     `json:"attempts"`
	Source      string  `json:"source"`
}

// SavePeerDatabase saves the peer database to disk
func (pm *PeerManager) SavePeerDatabase(path string) error {
	pm.addrBookMutex.RLock()
	pm.bannedMutex.RLock()
	defer pm.addrBookMutex.RUnlock()
	defer pm.bannedMutex.RUnlock()

	db := &PeerDatabase{
		Version:   1,
		Timestamp: time.Now().Unix(),
		Peers:     make([]*PeerDatabaseEntry, 0, len(pm.addrBook)),
		Banned:    make(map[string]int64),
	}

	// Save address book
	for _, entry := range pm.addrBook {
		db.Peers = append(db.Peers, &PeerDatabaseEntry{
			IP:          entry.Addr.IP,
			Port:        entry.Addr.Port,
			Services:    uint64(entry.Addr.Services),
			LastSeen:    entry.Addr.Timestamp,
			LastAttempt: entry.LastAttempt.Unix(),
			LastSuccess: entry.LastSuccess.Unix(),
			Attempts:    entry.Attempts,
			Source:      entry.Source,
		})
	}

	// Save ban list
	for addr, expiry := range pm.banned {
		db.Banned[addr] = expiry.Unix()
	}

	data, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal peer database: %w", err)
	}

	if err := os.WriteFile(path, data, 0600); err != nil { // (shannon #20)
		return fmt.Errorf("failed to write peer database: %w", err)
	}

	fmt.Printf("Saved %d peers to database\n", len(db.Peers))
	return nil
}

// LoadPeerDatabase loads the peer database from disk
func (pm *PeerManager) LoadPeerDatabase(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No database yet, that's fine
		}
		return fmt.Errorf("failed to read peer database: %w", err)
	}

	var db PeerDatabase
	if err := json.Unmarshal(data, &db); err != nil {
		return fmt.Errorf("failed to parse peer database: %w", err)
	}

	pm.addrBookMutex.Lock()
	pm.bannedMutex.Lock()
	defer pm.addrBookMutex.Unlock()
	defer pm.bannedMutex.Unlock()

	// Load peers
	loaded := 0
	for _, entry := range db.Peers {
		addr := &NetAddr{
			IP:        entry.IP,
			Port:      entry.Port,
			Services:  ServiceFlag(entry.Services),
			Timestamp: entry.LastSeen,
		}

		key := addr.Address()
		pm.addrBook[key] = &AddrBookEntry{
			Addr:        addr,
			LastAttempt: time.Unix(entry.LastAttempt, 0),
			LastSuccess: time.Unix(entry.LastSuccess, 0),
			Attempts:    entry.Attempts,
			Source:      entry.Source,
		}
		loaded++
	}

	// Load ban list
	now := time.Now()
	for addr, expiry := range db.Banned {
		expiryTime := time.Unix(expiry, 0)
		if expiryTime.After(now) {
			pm.banned[addr] = expiryTime
		}
	}

	fmt.Printf("Loaded %d peers from database\n", loaded)
	return nil
}

// PruneDeadPeers removes peers that haven't been seen in a long time
func (pm *PeerManager) PruneDeadPeers(maxAge time.Duration) int {
	pm.addrBookMutex.Lock()
	defer pm.addrBookMutex.Unlock()

	cutoff := time.Now().Add(-maxAge)
	pruned := 0

	for key, entry := range pm.addrBook {
		// Keep peers we've successfully connected to recently
		if !entry.LastSuccess.IsZero() && entry.LastSuccess.After(cutoff) {
			continue
		}

		// Keep peers we haven't tried yet or only tried recently
		if entry.Attempts == 0 || entry.LastAttempt.After(cutoff) {
			continue
		}

		// Keep seed nodes
		if entry.Source == "seed" {
			continue
		}

		// Prune this peer
		delete(pm.addrBook, key)
		pruned++
	}

	if pruned > 0 {
		fmt.Printf("Pruned %d dead peers\n", pruned)
	}
	return pruned
}

// startPeerDatabaseSaver periodically saves the peer database
func (pm *PeerManager) startPeerDatabaseSaver(path string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopCh:
			// Final save on shutdown
			pm.SavePeerDatabase(path)
			return
		case <-ticker.C:
			pm.SavePeerDatabase(path)
		}
	}
}

// ============================================================================
// EXPONENTIAL BACKOFF & RETRY LOGIC
// ============================================================================

// RetryState tracks retry attempts for a peer
type RetryState struct {
	Attempts    int
	LastAttempt time.Time
	NextRetry   time.Time
	Backoff     time.Duration
}

// CalculateBackoff computes the next backoff duration
func CalculateBackoff(attempts int, baseDelay, maxDelay time.Duration, multiplier float64) time.Duration {
	if attempts <= 0 {
		return baseDelay
	}

	backoff := baseDelay
	for i := 0; i < attempts; i++ {
		backoff = time.Duration(float64(backoff) * multiplier)
		if backoff > maxDelay {
			return maxDelay
		}
	}
	return backoff
}

// ConnectWithRetry attempts to connect with exponential backoff
func (pm *PeerManager) ConnectWithRetry(addr string, maxRetries int) error {
	baseDelay := 1 * time.Second
	maxDelay := 5 * time.Minute
	multiplier := 2.0

	for attempt := 0; attempt < maxRetries; attempt++ {
		err := pm.Connect(addr)
		if err == nil {
			return nil
		}

		if attempt < maxRetries-1 {
			backoff := CalculateBackoff(attempt, baseDelay, maxDelay, multiplier)
			fmt.Printf("Connection to %s failed, retrying in %v (attempt %d/%d)\n",
				addr, backoff, attempt+1, maxRetries)

			select {
			case <-pm.stopCh:
				return fmt.Errorf("shutdown requested")
			case <-time.After(backoff):
			}
		}
	}

	return fmt.Errorf("failed to connect after %d attempts", maxRetries)
}

// ============================================================================
// STARTUP SEQUENCE
// ============================================================================

// Bootstrap performs the initial network bootstrap
// 1. Try to connect to peers from peers.dat
// 2. If no connections after timeout, fall back to seed nodes
// 3. Use getaddr to discover more peers
func (pm *PeerManager) Bootstrap(config *NetworkConfig, peersFile string) error {
	fmt.Println("Starting network bootstrap...")

	// Store seed nodes for periodic fallback
	pm.seedNodes = config.SeedNodes

	// Load saved peers
	if err := pm.LoadPeerDatabase(peersFile); err != nil {
		fmt.Printf("Warning: Could not load peer database: %v\n", err)
	}

	// Start peer database saver
	go pm.startPeerDatabaseSaver(peersFile, config.PeerSaveInterval)

	// Try to connect to known peers first
	connected := pm.tryKnownPeers(config.SeedTimeout)

	// If we couldn't connect to any known peers, try seed nodes
	if connected == 0 {
		fmt.Println("No connections from peers.dat, trying seed nodes...")
		connected = pm.trySeedNodes(config.SeedNodes)
	}

	if connected == 0 {
		fmt.Println("Warning: Could not connect to any peers")
		// Continue anyway - we might get inbound connections
	} else {
		fmt.Printf("Bootstrap complete: connected to %d peers\n", connected)
	}

	return nil
}

// tryKnownPeers attempts to connect to peers from the address book
func (pm *PeerManager) tryKnownPeers(timeout time.Duration) int {
	pm.addrBookMutex.RLock()
	var candidates []string
	for _, entry := range pm.addrBook {
		candidates = append(candidates, entry.Addr.Address())
	}
	pm.addrBookMutex.RUnlock()

	if len(candidates) == 0 {
		return 0
	}

	// Shuffle for randomness
	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})

	fmt.Printf("Trying %d known peers (timeout: %v)...\n", len(candidates), timeout)

	deadline := time.Now().Add(timeout)
	connected := 0
	maxOutbound := pm.config.MaxOutbound

	for _, addr := range candidates {
		if time.Now().After(deadline) {
			break
		}

		if pm.OutboundCount() >= maxOutbound {
			break
		}

		// Try to connect (don't block too long on each)
		done := make(chan error, 1)
		go func(a string) {
			done <- pm.Connect(a)
		}(addr)

		select {
		case err := <-done:
			if err == nil {
				connected++
				fmt.Printf("Connected to known peer: %s\n", addr)
			}
		case <-time.After(pm.config.ConnectTimeout):
			// Timeout on this peer, try next
		}
	}

	return connected
}

// trySeedNodes attempts to connect to seed nodes until one succeeds
func (pm *PeerManager) trySeedNodes(seeds []string) int {
	if len(seeds) == 0 {
		return 0
	}

	fmt.Printf("Trying %d seed nodes...\n", len(seeds))

	connected := 0
	for _, seed := range seeds {
		// Add to address book
		pm.AddSeedNode(seed)

		// Try to connect
		if err := pm.Connect(seed); err == nil {
			connected++
			fmt.Printf("Connected to seed node: %s\n", seed)

			// One seed connection is enough to bootstrap
			// The getaddr exchange will give us more peers
			if connected >= 1 {
				return connected
			}
		} else {
			fmt.Printf("Failed to connect to seed %s: %v\n", seed, err)
		}
	}

	return connected
}

// ============================================================================
// NETWORK STATISTICS
// ============================================================================

// NetworkStats holds network statistics
type NetworkStats struct {
	PeerCount      int   `json:"peer_count"`
	InboundCount   int   `json:"inbound_count"`
	OutboundCount  int   `json:"outbound_count"`
	KnownAddresses int   `json:"known_addresses"`
	BannedCount    int   `json:"banned_count"`
	BytesSent      int64 `json:"bytes_sent"`
	BytesRecv      int64 `json:"bytes_recv"`
}

// GetNetworkStats returns current network statistics
func (pm *PeerManager) GetNetworkStats() *NetworkStats {
	pm.addrBookMutex.RLock()
	knownAddrs := len(pm.addrBook)
	pm.addrBookMutex.RUnlock()

	pm.bannedMutex.RLock()
	bannedCount := len(pm.banned)
	pm.bannedMutex.RUnlock()

	var bytesSent, bytesRecv int64
	for _, peer := range pm.GetActivePeers() {
		peer.mutex.RLock()
		bytesSent += int64(peer.BytesSent)
		bytesRecv += int64(peer.BytesRecv)
		peer.mutex.RUnlock()
	}

	return &NetworkStats{
		PeerCount:      pm.PeerCount(),
		InboundCount:   pm.InboundCount(),
		OutboundCount:  pm.OutboundCount(),
		KnownAddresses: knownAddrs,
		BannedCount:    bannedCount,
		BytesSent:      bytesSent,
		BytesRecv:      bytesRecv,
	}
}

// GetBannedPeers returns a list of banned peers
func (pm *PeerManager) GetBannedPeers() map[string]time.Time {
	pm.bannedMutex.RLock()
	defer pm.bannedMutex.RUnlock()

	result := make(map[string]time.Time)
	for addr, expiry := range pm.banned {
		result[addr] = expiry
	}
	return result
}
