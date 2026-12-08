package p2p

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Message codes.
const (
	msgHello      byte = 0x00
	msgAuth       byte = 0x01
	msgStatus     byte = 0x10
	msgGetBlocks  byte = 0x11
	msgBlocks     byte = 0x12
	msgNewBlock   byte = 0x13
	msgTxs        byte = 0x14
	msgProposal   byte = 0x15
	msgVote       byte = 0x16
	msgGetHeaders byte = 0x17
	msgHeaders    byte = 0x18
	msgDisconnect byte = 0x1f
)

const (
	maxBlocksPerReq = 128
	maxTxsPerMsg    = 256
	knownCacheSize  = 8192
	sendQueueSize   = 512
)

type statusMsg struct {
	Head     uint64
	HeadHash common.Hash
	Oldest   uint64 // lowest block whose body this node still serves (0 = archive)
}

type getBlocksMsg struct {
	From  uint64
	Count uint64 // at most this many blocks (0 = up to the size limit)
}

type getHeadersMsg struct {
	From uint64
}

// headersMsg answers getHeadersMsg: headers from From to the next anchor
// (or the head) and the commit certificate of the last one.
type headersMsg struct {
	Headers []*types.Header
	Cert    *types.CommitCert `rlp:"nil"`
}

type disconnectMsg struct{ Reason string }

// knownSet is a bounded FIFO set of hashes.
type knownSet struct {
	mu    sync.Mutex
	set   map[common.Hash]struct{}
	order []common.Hash
}

func newKnownSet() *knownSet { return &knownSet{set: map[common.Hash]struct{}{}} }

func (k *knownSet) Add(h common.Hash) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.set[h]; ok {
		return
	}
	if len(k.order) >= knownCacheSize {
		delete(k.set, k.order[0])
		k.order = k.order[1:]
	}
	k.set[h] = struct{}{}
	k.order = append(k.order, h)
}

func (k *knownSet) Has(h common.Hash) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.set[h]
	return ok
}

type outMsg struct {
	code byte
	val  interface{}
}

// Peer is a connected remote node.
type Peer struct {
	c        *conn
	trusted  bool
	id       NodeID // zero for public peers
	addr     net.Addr
	inbound  bool
	head     atomic.Uint64
	oldest   atomic.Uint64 // lowest block the peer can serve
	knownTx  *knownSet
	knownBlk *knownSet
	knownCon *knownSet
	queue    chan outMsg
	closed   chan struct{}
	once     sync.Once

	// blocksQueued counts GetBlocks responses queued but not yet written. A
	// syncing node waits for each response before asking again, so more than
	// maxQueuedBlockResponses means the peer requests without reading.
	blocksQueued atomic.Int32
	lastStatus   time.Time // read loop only
}

const (
	maxQueuedBlockResponses = 2
	syncBanTime             = 30 * time.Minute // a peer that served bad sync data, or none in time
	minStatusInterval       = time.Second
)

func newPeer(c *conn, res *handshakeResult, inbound bool) *Peer {
	return &Peer{
		c: c, trusted: res.Trusted, id: res.ID, addr: c.fd.RemoteAddr(), inbound: inbound,
		knownTx: newKnownSet(), knownBlk: newKnownSet(), knownCon: newKnownSet(),
		queue: make(chan outMsg, sendQueueSize), closed: make(chan struct{}),
	}
}

func (p *Peer) String() string {
	kind := "public"
	if p.trusted {
		kind = "trusted:" + p.id.Hex()[:10]
	}
	dir := "out"
	if p.inbound {
		dir = "in"
	}
	return fmt.Sprintf("%s/%s/%s", p.addr, kind, dir)
}

// Trusted reports whether this is a PSK-authenticated, encrypted link.
func (p *Peer) Trusted() bool { return p.trusted }
func (p *Peer) ID() NodeID    { return p.id }
func (p *Peer) Head() uint64  { return p.head.Load() }

// send queues a message; gossip is dropped (not blocked) if the peer is slow.
func (p *Peer) send(code byte, val interface{}) bool {
	select {
	case p.queue <- outMsg{code, val}:
		return true
	case <-p.closed:
		return false
	default:
		return false
	}
}

func (p *Peer) writeLoop() {
	for {
		select {
		case m := <-p.queue:
			err := p.c.WriteMsg(m.code, m.val)
			if m.code == msgBlocks || m.code == msgHeaders {
				p.blocksQueued.Add(-1)
			}
			if err != nil {
				p.close()
				return
			}
		case <-p.closed:
			return
		}
	}
}

func (p *Peer) close() {
	p.once.Do(func() {
		close(p.closed)
		p.c.Close()
	})
}

func (p *Peer) sendTxs(txs []*types.Transaction) {
	var out []*types.Transaction
	for _, tx := range txs {
		if !p.knownTx.Has(tx.Hash()) {
			p.knownTx.Add(tx.Hash())
			out = append(out, tx)
		}
	}
	if len(out) > 0 {
		p.send(msgTxs, out)
	}
}

func (p *Peer) sendNewBlock(bc *types.BlockAndCert) {
	if p.knownBlk.Has(bc.Block.Hash()) {
		return
	}
	p.knownBlk.Add(bc.Block.Hash())
	p.send(msgNewBlock, bc)
}
