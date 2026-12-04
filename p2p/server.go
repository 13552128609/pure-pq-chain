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

	mu    sync.Mutex
	peers map[*Peer]struct{}
	ln    net.Listener

	syncMu sync.Mutex // one block download at a time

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
	return &Server{
		cfg: cfg, chain: chain, pool: pool, log: cfg.Logger,
		peers: map[*Peer]struct{}{},
		hs: &HandshakeConfig{
			ChainID: chain.Config().ChainID.Uint64(),
			Genesis: chain.GetBlockByNumber(0).Hash(),
			NodeKey: cfg.NodeKey,
			PSK:     cfg.PSK,
			Allowed: func(id NodeID) bool { return allowed[id] },
		},
	}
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
		d := net.Dialer{Timeout: 5 * time.Second}
		fd, err := d.DialContext(s.ctx, "tcp", sp.Addr)
		if err == nil {
			c := newConn(fd)
			var res *handshakeResult
			res, err = s.hs.initiate(c, sp.Trusted, sp.ID)
			if err != nil {
				c.Close()
			} else {
				backoff = time.Second
				s.runPeer(newPeer(c, res, false)) // blocks until disconnect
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

// runPeer registers p and serves it until it disconnects.
func (s *Server) runPeer(p *Peer) {
	s.mu.Lock()
	if p.trusted {
		for q := range s.peers {
			if q.trusted && q.id == p.id { // keep a single link per trusted node
				s.mu.Unlock()
				p.close()
				return
			}
		}
	}
	s.peers[p] = struct{}{}
	s.mu.Unlock()
	s.log.Info("peer connected", "peer", p.String())

	go p.writeLoop()
	head := s.chain.CurrentBlock()
	p.send(msgStatus, &statusMsg{Head: head.Number(), HeadHash: head.Hash()})
	if pending := s.pool.Pending(); len(pending) > 0 {
		p.sendTxs(pending)
	}

	err := s.readLoop(p)
	p.close()
	s.mu.Lock()
	delete(s.peers, p)
	s.mu.Unlock()
	s.log.Info("peer disconnected", "peer", p.String(), "err", err)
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
		if m.Head > s.chain.CurrentBlock().Number() {
			go s.syncWith(p)
		}

	case msgGetBlocks:
		var m getBlocksMsg
		if rlp.DecodeBytes(payload, &m) != nil {
			return errProtocol
		}
		if m.Count > maxBlocksPerReq {
			m.Count = maxBlocksPerReq
		}
		var (
			out  []*types.Block
			size uint64
		)
		for n := m.From; n < m.From+m.Count; n++ {
			b := s.chain.GetBlockByNumber(n)
			if b == nil || size+b.Size() > MaxFrameSize-64*1024 {
				break
			}
			size += b.Size()
			out = append(out, b)
		}
		p.send(msgBlocks, out)

	case msgBlocks:
		var blocks []*types.Block
		if rlp.DecodeBytes(payload, &blocks) != nil {
			return errProtocol
		}
		return s.importBlocks(p, blocks)

	case msgNewBlock:
		b := new(types.Block)
		if rlp.DecodeBytes(payload, b) != nil {
			return errProtocol
		}
		p.knownBlk.Add(b.Hash())
		if b.Number() > p.Head() {
			p.head.Store(b.Number())
		}
		head := s.chain.CurrentBlock().Number()
		switch {
		case b.Number() <= head:
			// already have (or competing old block): ignore
		case b.Number() == head+1:
			if err := s.chain.InsertBlock(b); err != nil && !errors.Is(err, core.ErrKnownBlock) {
				if b.ParentHash() == s.chain.CurrentBlock().Hash() {
					// Extends our head but is invalid: the peer relayed garbage.
					s.log.Warn("invalid block from peer", "peer", p.String(), "number", b.Number(), "err", err)
					return errProtocol
				}
			}
		default:
			go s.syncWith(p)
		}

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

// syncWith downloads blocks from p until we reach its head.
func (s *Server) syncWith(p *Peer) {
	if !s.syncMu.TryLock() {
		return // a sync is already running
	}
	defer s.syncMu.Unlock()
	head := s.chain.CurrentBlock().Number()
	if p.Head() <= head {
		return
	}
	s.log.Info("syncing", "peer", p.String(), "from", head+1, "target", p.Head())
	p.send(msgGetBlocks, &getBlocksMsg{From: head + 1, Count: maxBlocksPerReq})
}

func (s *Server) importBlocks(p *Peer, blocks []*types.Block) error {
	for _, b := range blocks {
		p.knownBlk.Add(b.Hash())
		head := s.chain.CurrentBlock()
		if b.Number() <= head.Number() {
			continue
		}
		if err := s.chain.InsertBlock(b); err != nil {
			if errors.Is(err, core.ErrKnownBlock) {
				continue
			}
			s.log.Warn("sync: invalid block", "peer", p.String(), "number", b.Number(), "err", err)
			return errProtocol
		}
	}
	// Keep going if the peer is still ahead.
	if len(blocks) > 0 && p.Head() > s.chain.CurrentBlock().Number() {
		go s.syncWith(p)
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
			for _, p := range s.Peers() {
				p.sendNewBlock(ev.Block)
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
			head := s.chain.CurrentBlock()
			for _, p := range s.Peers() {
				p.send(msgStatus, &statusMsg{Head: head.Number(), HeadHash: head.Hash()})
			}
		}
	}
}
