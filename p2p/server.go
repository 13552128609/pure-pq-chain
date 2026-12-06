package p2p

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/txpool"
)

// StaticPeer is a peer the server keeps connected.
type StaticPeer struct {
	Addr    string
	Trusted bool
	ID      NodeID // required for trusted peers
}

// ParsePeers parses "host:port" (public) and "0xID@host:port" (trusted) entries.
func ParsePeers(s string) ([]StaticPeer, error) {
	var out []StaticPeer
	for _, e := range strings.Split(s, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if id, addr, ok := strings.Cut(e, "@"); ok {
			if !common.IsHexAddress(id) {
				return nil, errors.New("p2p: bad node id in " + e)
			}
			out = append(out, StaticPeer{Addr: addr, Trusted: true, ID: common.HexToAddress(id)})
		} else {
			out = append(out, StaticPeer{Addr: e})
		}
	}
	return out, nil
}

// Config configures the P2P server.
type Config struct {
	ListenAddr   string // "" = do not listen
	NodeKey      *pq.PrivateKey
	PSK          []byte   // nil = no trusted links
	TrustedIDs   []NodeID // allowlist for trusted links (static trusted peers are added automatically)
	StaticPeers  []StaticPeer
	MaxPeers     int
	Logger       *slog.Logger
	StatusPeriod time.Duration
}

// Server runs the P2P protocol on top of a chain and pool.
type Server struct {
	cfg   Config
	chain *core.BlockChain
	pool  *txpool.Pool
	hs    *HandshakeConfig
	log   *slog.Logger

	mu      sync.Mutex
	peers   map[*Peer]struct{}
	dialing map[string]bool // static peer addresses being kept connected
	ln      net.Listener

	allowMu sync.RWMutex
	allowed map[NodeID]bool // local trusted-link allowlist (on-chain validators are always allowed)

	sync syncState

	consMu    sync.RWMutex
	consensus Consensus
	seenCons  *knownSet

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewServer(cfg Config, chain *core.BlockChain, pool *txpool.Pool) *Server {
	if cfg.MaxPeers == 0 {
		cfg.MaxPeers = 50
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.StatusPeriod == 0 {
		cfg.StatusPeriod = 10 * time.Second
	}
	allowed := map[NodeID]bool{}
	for _, id := range cfg.TrustedIDs {
		allowed[id] = true
	}
	for _, sp := range cfg.StaticPeers {
		if sp.Trusted {
			allowed[sp.ID] = true
		}
	}
	dialing := map[string]bool{}
	for _, sp := range cfg.StaticPeers {
		dialing[strings.ToLower(sp.Addr)] = true
	}
	s := &Server{
		cfg: cfg, chain: chain, pool: pool, log: cfg.Logger,
		peers:    map[*Peer]struct{}{},
		dialing:  dialing,
		allowed:  allowed,
		seenCons: newKnownSet(),
	}
	s.hs = &HandshakeConfig{
		ChainID: chain.Config().ChainID.Uint64(),
		Genesis: chain.GetBlockByNumber(0).Hash(),
		NodeKey: cfg.NodeKey,
		PSK:     cfg.PSK,
		// Trusted links: locally configured nodes (own sentries) plus the
		// node IDs of the current on-chain validator set — the validator
		// allowlist is never distributed by hand.
		Allowed: func(id NodeID) bool {
			s.allowMu.RLock()
			ok := s.allowed[id]
			s.allowMu.RUnlock()
			if ok {
				return true
			}
			vs := chain.CurrentValidators()
			return vs != nil && vs.HasNode(id)
		},
	}
	return s
}

// Start begins listening, dialing static peers and broadcasting.
func (s *Server) Start() error {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if s.cfg.ListenAddr != "" {
		ln, err := net.Listen("tcp", s.cfg.ListenAddr)
		if err != nil {
			return err
		}
		s.ln = ln
		s.log.Info("P2P listening", "addr", ln.Addr().String(), "nodeID", s.cfg.NodeKey.Address(), "trustedLinks", s.cfg.PSK != nil)
		s.wg.Add(1)
		go s.acceptLoop()
	}
	for _, sp := range s.cfg.StaticPeers {
		s.wg.Add(1)
		go s.dialLoop(sp)
	}
	s.wg.Add(3)
	go s.broadcastBlocks()
	go s.broadcastTxs()
	go s.statusLoop()
	return nil
}

// ListenAddr returns the bound listener address.
func (s *Server) ListenAddr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

func (s *Server) Stop() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	if s.ln != nil {
		s.ln.Close()
	}
	s.mu.Lock()
	for p := range s.peers {
		p.close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// Peers returns a snapshot of connected peers.
func (s *Server) Peers() []*Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Peer, 0, len(s.peers))
	for p := range s.peers {
		out = append(out, p)
	}
	return out
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		fd, err := s.ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			if s.peerCount() >= s.cfg.MaxPeers {
				fd.Close()
				return
			}
			c := newConn(fd)
			res, err := s.hs.respond(c)
			if err != nil {
				s.log.Debug("inbound handshake failed", "remote", fd.RemoteAddr(), "err", err)
				c.Close()
				return
			}
			s.runPeer(newPeer(c, res, true))
		}()
	}
}

func (s *Server) dialLoop(sp StaticPeer) {
	defer s.wg.Done()
	backoff := time.Second
	for s.ctx.Err() == nil {
		// Already linked to this trusted node (e.g. it dialed us): do not open
		// a second connection - every handshake costs both sides an SLH-DSA
		// signature, and redialing a deduplicated link caused a handshake storm.
		if sp.Trusted && s.hasTrusted(sp.ID) {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		d := net.Dialer{Timeout: 5 * time.Second}
		fd, err := d.DialContext(s.ctx, "tcp", sp.Addr)
		if err == nil {
			c := newConn(fd)
			var res *handshakeResult
			res, err = s.hs.initiate(c, sp.Trusted, sp.ID)
			if err != nil {
				c.Close()
			} else if s.runPeer(newPeer(c, res, false)) { // blocks until disconnect
				backoff = time.Second
			}
		}
		if err != nil {
			s.log.Debug("dial failed", "addr", sp.Addr, "err", err)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Server) peerCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peers)
}

func (s *Server) hasTrusted(id NodeID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for q := range s.peers {
		if q.trusted && q.id == id {
			return true
		}
	}
	return false
}

// preferred reports whether p is the link both ends keep when two trusted
// nodes dial each other simultaneously: the one initiated by the lower ID.
func (s *Server) preferred(p *Peer) bool {
	self := s.cfg.NodeKey.Address()
	initiator, responder := self, p.id
	if p.inbound {
		initiator, responder = p.id, self
	}
	return initiator.Cmp(responder) < 0
}

// runPeer registers p and serves it until it disconnects. It returns false
// if p was dropped as a duplicate trusted link.
func (s *Server) runPeer(p *Peer) bool {
	s.mu.Lock()
	if p.trusted {
		for q := range s.peers {
			if q.trusted && q.id == p.id { // keep a single link per trusted node
				if s.preferred(p) && !s.preferred(q) {
					delete(s.peers, q)
					q.close()
					break
				}
				s.mu.Unlock()
				p.close()
				return false
			}
		}
	}
	s.peers[p] = struct{}{}
	s.mu.Unlock()
	s.log.Info("peer connected", "peer", p.String())

	go p.writeLoop()
	p.send(msgStatus, s.status())
	if pending := s.pool.Pending(); len(pending) > 0 {
		p.sendTxs(pending)
	}

	err := s.readLoop(p)
	p.close()
	s.mu.Lock()
	delete(s.peers, p)
	s.mu.Unlock()
	s.log.Info("peer disconnected", "peer", p.String(), "err", err)
	return true
}

var errProtocol = errors.New("p2p: protocol violation")

func (s *Server) readLoop(p *Peer) error {
	for {
		code, payload, err := p.c.ReadMsg()
		if err != nil {
			return err
		}
		if err := s.handle(p, code, payload); err != nil {
			p.c.WriteMsg(msgDisconnect, &disconnectMsg{Reason: err.Error()})
			return err
		}
	}
}

func (s *Server) handle(p *Peer, code byte, payload []byte) error {
	switch code {
	case msgStatus:
		var m statusMsg
		if rlp.DecodeBytes(payload, &m) != nil {
			return errProtocol
		}
		p.head.Store(m.Head)
		p.oldest.Store(m.Oldest)
		if m.Head > s.chain.CurrentBlock().Number() {
			s.syncWith(p)
		}

	case msgGetBlocks:
		var m getBlocksMsg
		if rlp.DecodeBytes(payload, &m) != nil {
			return errProtocol
		}
		p.send(msgBlocks, s.chain.SyncRange(m.From, MaxFrameSize-1024*1024))

	case msgBlocks:
		var run []types.BlockAndCert
		if rlp.DecodeBytes(payload, &run) != nil {
			return errProtocol
		}
		return s.onBlocks(p, run)

	case msgNewBlock:
		var bc types.BlockAndCert
		if rlp.DecodeBytes(payload, &bc) != nil || bc.Block == nil {
			return errProtocol
		}
		b := bc.Block
		p.knownBlk.Add(b.Hash())
		if b.Number() > p.Head() {
			p.head.Store(b.Number())
		}
		head := s.chain.CurrentBlock().Number()
		switch {
		case b.Number() <= head:
		case b.Number() == head+1:
			if err := s.chain.InsertBlock(b, bc.Cert); err != nil && !errors.Is(err, core.ErrKnownBlock) {
				if b.ParentHash() == s.chain.CurrentBlock().Hash() {
					s.log.Warn("invalid block from peer", "peer", p.String(), "number", b.Number(), "err", err)
					return errProtocol
				}
			}
		default:
			s.syncWith(p)
		}

	case msgProposal, msgVote:
		if !p.trusted {
			return errProtocol // consensus traffic only on authenticated validator links
		}
		return s.onConsensus(p, code, payload)

	case msgTxs:
		var txs []*types.Transaction
		if rlp.DecodeBytes(payload, &txs) != nil {
			return errProtocol
		}
		if len(txs) > maxTxsPerMsg {
			return errProtocol
		}
		for _, tx := range txs {
			p.knownTx.Add(tx.Hash())
			if err := s.pool.Add(tx); errors.Is(err, types.ErrInvalidSig) {
				s.log.Warn("peer sent tx with invalid signature", "peer", p.String(), "tx", tx.Hash())
				return errProtocol
			}
		}

	case msgDisconnect:
		var m disconnectMsg
		rlp.DecodeBytes(payload, &m)
		return errors.New("remote disconnect: " + m.Reason)

	default:
		return errProtocol
	}
	return nil
}

// syncState tracks the single in-flight block download.
type syncState struct {
	mu       sync.Mutex
	peer     *Peer
	buf      []types.BlockAndCert // downloaded, waiting for a run-ending certificate
	inflight bool
	deadline time.Time
}

func (s *Server) status() *statusMsg {
	head := s.chain.CurrentBlock()
	return &statusMsg{Head: head.Number(), HeadHash: head.Hash(), Oldest: s.chain.OldestAvailable()}
}

// canServe reports whether p still stores block n (pruned nodes expire history).
func canServe(p *Peer, n uint64) bool { return p.Head() >= n && p.oldest.Load() <= n }

// syncWith starts downloading from p if it is ahead and no sync is running.
// If p has already expired the blocks we need, another peer that still has
// them (e.g. an archive node) is used instead.
func (s *Server) syncWith(p *Peer) {
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()
	if s.sync.inflight && time.Now().Before(s.sync.deadline) {
		return
	}
	head := s.chain.CurrentBlock().Number()
	if p.Head() <= head {
		return
	}
	if !canServe(p, head+1+uint64(len(s.sync.buf))) {
		alt := s.pickSyncPeer(head + 1)
		if alt == nil {
			s.log.Warn("no connected peer still stores the blocks we need; connect to an archive node",
				"from", head+1, "peer", p.String(), "peerOldest", p.oldest.Load())
			return
		}
		p = alt
	}
	if s.sync.peer != p {
		s.sync.buf = nil
	}
	s.sync.peer = p
	s.requestNextLocked(head)
}

// pickSyncPeer returns the peer with the highest head that still stores block n.
func (s *Server) pickSyncPeer(n uint64) *Peer {
	var best *Peer
	for _, q := range s.Peers() {
		if canServe(q, n) && (best == nil || q.Head() > best.Head()) {
			best = q
		}
	}
	return best
}

func (s *Server) requestNextLocked(head uint64) {
	from := head + 1 + uint64(len(s.sync.buf))
	s.sync.inflight = true
	s.sync.deadline = time.Now().Add(15 * time.Second)
	s.log.Debug("sync request", "peer", s.sync.peer.String(), "from", from, "target", s.sync.peer.Head())
	s.sync.peer.send(msgGetBlocks, &getBlocksMsg{From: from, Count: maxBlocksPerReq})
}

// onBlocks buffers a downloaded run and imports every prefix that ends with
// a commit certificate (earlier blocks are proven through parent hashes).
func (s *Server) onBlocks(p *Peer, run []types.BlockAndCert) error {
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()
	if p != s.sync.peer {
		return nil // unsolicited
	}
	s.sync.inflight = false
	if len(run) == 0 {
		// The peer no longer has these blocks: remember that and try another.
		from := s.chain.CurrentBlock().Number() + 1 + uint64(len(s.sync.buf))
		if p.oldest.Load() <= from {
			p.oldest.Store(from + 1)
		}
		s.sync.buf = nil
		if alt := s.pickSyncPeer(s.chain.CurrentBlock().Number() + 1); alt != nil {
			s.sync.peer = alt
			s.requestNextLocked(s.chain.CurrentBlock().Number())
		}
		return nil
	}
	head := s.chain.CurrentBlock().Number()
	// Drop what we already have (another path may have advanced the head).
	for len(s.sync.buf) > 0 && s.sync.buf[0].Block.Number() <= head {
		s.sync.buf = s.sync.buf[1:]
	}
	want := head + 1 + uint64(len(s.sync.buf))
	for len(run) > 0 && run[0].Block.Number() < want {
		run = run[1:]
	}
	if len(run) == 0 || run[0].Block.Number() != want {
		s.sync.buf = nil
		return nil
	}
	for _, x := range run {
		if x.Block == nil {
			return errProtocol
		}
		p.knownBlk.Add(x.Block.Hash())
	}
	s.sync.buf = append(s.sync.buf, run...)
	if len(s.sync.buf) > 4*core.CertInterval {
		s.log.Warn("sync: peer sent too many blocks without a certificate", "peer", p.String())
		s.sync.buf = nil
		return errProtocol
	}
	last := -1
	for i, x := range s.sync.buf {
		if x.Cert != nil {
			last = i
		}
	}
	if last >= 0 {
		// Import epoch by epoch: InsertChain refuses runs crossing a boundary.
		cfg := s.chain.Config()
		chunk := s.sync.buf[:last+1]
		for len(chunk) > 0 {
			end := len(chunk) - 1
			for i, x := range chunk {
				if cfg.IsEpochEnd(x.Block.Number()) {
					end = i
					break
				}
			}
			n, err := s.chain.InsertChain(chunk[:end+1])
			if err != nil {
				s.log.Warn("sync: invalid blocks", "peer", p.String(), "imported", n, "err", err)
				s.sync.buf = nil
				return errProtocol
			}
			chunk = chunk[end+1:]
		}
		s.sync.buf = s.sync.buf[last+1:]
	}
	head = s.chain.CurrentBlock().Number()
	if p.Head() > head+uint64(len(s.sync.buf)) || (len(s.sync.buf) > 0 && last < 0) {
		s.requestNextLocked(head)
	}
	return nil
}

func (s *Server) broadcastBlocks() {
	defer s.wg.Done()
	ch := s.chain.SubscribeChainHead()
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev := <-ch:
			bc := &types.BlockAndCert{Block: ev.Block, Cert: s.chain.GetCommitCert(ev.Block.Number())}
			for _, p := range s.Peers() {
				p.sendNewBlock(bc)
			}
		}
	}
}

func (s *Server) broadcastTxs() {
	defer s.wg.Done()
	ch := s.pool.SubscribeNewTxs()
	for {
		select {
		case <-s.ctx.Done():
			return
		case tx := <-ch:
			batch := []*types.Transaction{tx}
		drain:
			for len(batch) < maxTxsPerMsg {
				select {
				case t := <-ch:
					batch = append(batch, t)
				default:
					break drain
				}
			}
			for _, p := range s.Peers() {
				p.sendTxs(batch)
			}
		}
	}
}

func (s *Server) statusLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.StatusPeriod)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			st := s.status()
			for _, p := range s.Peers() {
				p.send(msgStatus, st)
			}
		}
	}
}
