package p2p

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/txpool"
)

// Before a peer is established only small frames are accepted, and the
// oversized header is rejected without waiting for (or allocating) a body.
func TestHandshakeFrameCap(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	c := newConn(b)
	go a.Write(binary.BigEndian.AppendUint32(nil, 1<<20)) // 1 MB header, no body
	done := make(chan error, 1)
	go func() { _, _, err := c.ReadMsg(); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("got %v, want ErrFrameTooLarge", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadMsg waited for the body of an oversized handshake frame")
	}
}

// An established peer that announces a frame and then stalls is dropped
// after the frame read timeout instead of holding the connection forever.
func TestStalledFrameTimesOut(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	c := newConn(b)
	c.established()
	c.readTimeout = 200 * time.Millisecond
	go a.Write(append(binary.BigEndian.AppendUint32(nil, 1000), make([]byte, 10)...))
	start := time.Now()
	_, _, err := c.ReadMsg()
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("got %v, want a timeout", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout took too long")
	}
}

// Frames larger than one read chunk still arrive intact.
func TestLargeFrameRoundTrip(t *testing.T) {
	a, b := net.Pipe()
	ca, cb := newConn(a), newConn(b)
	ca.established()
	cb.established()
	payload := make([]byte, 3*1024*1024+17)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	go ca.WriteMsg(msgTxs, payload)
	code, got, err := cb.ReadMsg()
	if err != nil || code != msgTxs {
		t.Fatalf("read: %v code %d", err, code)
	}
	var back []byte
	if err := rlp.DecodeBytes(got, &back); err != nil || len(back) != len(payload) || back[len(back)-1] != payload[len(payload)-1] {
		t.Fatalf("payload mismatch: %v len %d", err, len(back))
	}
}

func limitsServer(t *testing.T, listen string) (*Server, *core.BlockChain) {
	t.Helper()
	val, err := pq.KeyFromSeed(pq.AlgSLHDSASHAKE128f, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	pub := val.Public()
	g := &core.Genesis{ChainID: 7, Timestamp: 1_700_000_000, GasLimit: 30_000_000, BlockPeriod: 5,
		MinGasPrice: (*math.HexOrDecimal256)(big.NewInt(1)), Alloc: map[common.Address]core.GenesisAccount{},
		Validators: []core.Validator{{Address: val.Address(), Alg: pub.Alg.String(), PubKey: hex.EncodeToString(pub.Bytes), NodeID: common.Address{9}}}}
	db, _ := core.OpenDatabase("")
	chain, err := core.NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	s := NewServer(Config{ListenAddr: listen, NodeKey: nodeKey(t, 5), Logger: log, StatusPeriod: time.Hour}, chain, txpool.New(chain))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, chain
}

// testPeer is a registered-looking peer whose write loop is not running, so
// everything sent to it stays queued.
func testPeer() (*Peer, net.Conn) {
	a, b := net.Pipe()
	p := newPeer(newConn(b), &handshakeResult{}, true)
	return p, a
}

// One host cannot hold more than maxInboundPerIP inbound connections.
func TestInboundPerIPLimit(t *testing.T) {
	loopbackExempt = false
	t.Cleanup(func() { loopbackExempt = true }) // runs after the server's Stop (cleanups are LIFO)
	s, _ := limitsServer(t, "127.0.0.1:0")
	var conns []net.Conn
	for i := 0; i < maxInboundPerIP+3; i++ {
		c, err := net.Dial("tcp", s.ListenAddr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	closed := 0
	for _, c := range conns {
		c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); errors.Is(err, io.EOF) {
			closed++
		}
	}
	if closed != 3 {
		t.Fatalf("%d connections closed by the server, want 3 (limit %d per IP)", closed, maxInboundPerIP)
	}
}

// A peer that keeps requesting blocks without reading the responses is
// disconnected instead of piling responses up in its send queue.
func TestGetBlocksWithoutReading(t *testing.T) {
	s, _ := limitsServer(t, "")
	p, _ := testPeer()
	req, _ := rlp.EncodeToBytes(&getBlocksMsg{From: 1, Count: maxBlocksPerReq})
	for i := 0; i < maxQueuedBlockResponses; i++ {
		if err := s.handle(p, msgGetBlocks, req); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := s.handle(p, msgGetBlocks, req); !errors.Is(err, errProtocol) {
		t.Fatalf("request beyond the queue limit: %v, want protocol error", err)
	}
}

// Blocks that arrive while no request is outstanding are ignored, and a
// response whose blocks do not link to our head is a protocol violation.
func TestSyncRejectsUnsolicitedAndUnlinked(t *testing.T) {
	s, chain := limitsServer(t, "")
	p, _ := testPeer()
	p.head.Store(10)
	unlinked := []types.BlockAndCert{{Block: types.NewBlock(&types.Header{Number: 1, ParentHash: common.Hash{0xde, 0xad}}, nil)}}

	s.sync.peer, s.sync.inflight = p, false
	if err := s.onBlocks(p, unlinked); err != nil || len(s.sync.buf) != 0 {
		t.Fatalf("unsolicited blocks: err %v, buffered %d", err, len(s.sync.buf))
	}
	s.sync.inflight = true
	if err := s.onBlocks(p, unlinked); !errors.Is(err, errProtocol) {
		t.Fatalf("unlinked blocks: %v, want protocol error", err)
	}
	linked := []types.BlockAndCert{{Block: types.NewBlock(&types.Header{Number: 1, ParentHash: chain.CurrentBlock().Hash()}, nil)}}
	s.sync.inflight = true
	if err := s.onBlocks(p, linked); err != nil || len(s.sync.buf) != 1 {
		t.Fatalf("linked block: err %v, buffered %d", err, len(s.sync.buf))
	}
}

// A sync peer that does not answer before the deadline is banned from
// serving sync, so a fake Status cannot hold the sync slot forever.
func TestSyncPeerTimeoutBans(t *testing.T) {
	s, _ := limitsServer(t, "")
	liar, _ := testPeer()
	liar.head.Store(1_000_000)
	s.sync.mu.Lock()
	s.sync.peer, s.sync.inflight, s.sync.deadline = liar, true, time.Now().Add(-time.Second)
	s.sync.mu.Unlock()
	s.syncWith(liar)
	if !liar.syncBanned() {
		t.Fatal("timed-out sync peer not banned")
	}
	// The banned peer is not picked again, even with the highest head.
	if q := s.pickSyncPeer(1); q == liar {
		t.Fatal("banned peer picked as sync source")
	}
}

// fakeEngine ignores messages until ready, then accepts them.
type fakeEngine struct {
	ready bool
	votes int
}

func (f *fakeEngine) AddProposal(*types.Proposal) error { return nil }
func (f *fakeEngine) AddVote(*types.Vote) error {
	if !f.ready {
		return types.ErrConsensusIgnored
	}
	f.votes++
	return nil
}

// A consensus message the engine could not use yet (no engine attached, or
// outside its window) must not be recorded as seen: the sender rebroadcasts
// the same bytes, and once the message is usable the copy must get through.
func TestIgnoredConsensusMessageIsNotRecorded(t *testing.T) {
	s, _ := limitsServer(t, "")
	p, _ := testPeer()
	payload, _ := rlp.EncodeToBytes(&types.Vote{Type: types.Prevote, Height: 5, Validator: common.Address{1}, Sig: []byte{1}})

	// 1. No engine attached yet (start-up window).
	if err := s.onConsensus(p, msgVote, payload); err != nil {
		t.Fatal(err)
	}
	// 2. Engine attached but the message is outside its window.
	eng := &fakeEngine{}
	s.SetConsensus(eng)
	if err := s.onConsensus(p, msgVote, payload); err != nil {
		t.Fatal(err)
	}
	// 3. The engine can use it now: the same bytes must reach it.
	eng.ready = true
	if err := s.onConsensus(p, msgVote, payload); err != nil {
		t.Fatal(err)
	}
	if eng.votes != 1 {
		t.Fatalf("engine received the rebroadcast %d times, want 1", eng.votes)
	}
	// 4. Once accepted, further copies are deduplicated.
	s.onConsensus(p, msgVote, payload)
	if eng.votes != 1 {
		t.Fatalf("accepted message delivered again (%d)", eng.votes)
	}
}
