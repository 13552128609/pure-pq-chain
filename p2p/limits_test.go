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

// sourceChain builds, on the same genesis as limitsServer, a chain of n
// blocks with stored certificates: the honest side of a sync.
func sourceChain(t *testing.T, server *core.BlockChain, n int) *core.BlockChain {
	t.Helper()
	val, _ := pq.KeyFromSeed(pq.AlgSLHDSASHAKE128f, make([]byte, 32))
	db, _ := core.OpenDatabase("")
	src, err := core.NewBlockChain(db, server.Genesis())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		res, err := src.BuildBlock(src.CurrentBlock().Time()+5, nil, val)
		if err != nil {
			t.Fatal(err)
		}
		b := res.Block
		sig, _ := val.Sign(types.DomainVote, types.VoteSignBytes(src.Config().ChainID, types.Precommit, b.Number(), 0, b.Hash()))
		cert := &types.CommitCert{Height: b.Number(), BlockHash: b.Hash(), Sigs: []types.CommitSig{{Index: 0, Sig: sig}}}
		if err := src.InsertBlock(b, cert); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

// Header-first sync: headers are verified against the certificate before
// any body is requested; bodies are imported one by one as they arrive.
// Unsolicited answers are ignored; headers that do not verify, or bodies
// that do not match the verified headers, get the peer banned from sync.
func TestHeaderFirstSync(t *testing.T) {
	s, chain := limitsServer(t, "")
	src := sourceChain(t, chain, 3)
	hs, cert := src.SyncHeaders(1)
	if len(hs) != 3 || cert == nil || cert.Height != 3 {
		t.Fatalf("SyncHeaders: %d headers, cert %v", len(hs), cert)
	}
	p, _ := testPeer()
	p.head.Store(3)

	// Unsolicited headers / blocks change nothing.
	if err := s.onHeaders(p, &headersMsg{Headers: hs, Cert: cert}); err != nil || s.sync.phase != syncIdle {
		t.Fatalf("unsolicited headers: %v phase %d", err, s.sync.phase)
	}
	// Solicited headers that verify: the target is set, bodies requested.
	s.sync.peer, s.sync.phase = p, syncHeaders
	if err := s.onHeaders(p, &headersMsg{Headers: hs, Cert: cert}); err != nil || s.sync.phase != syncBodies || s.sync.target.To() != 3 {
		t.Fatalf("valid headers: %v phase %d", err, s.sync.phase)
	}
	// Bodies arrive and are imported immediately, in order.
	run := src.SyncRange(1, 8<<20)
	if err := s.onBlocks(p, run[:1]); err != nil || chain.CurrentBlock().Number() != 1 {
		t.Fatalf("first body: %v head %d", err, chain.CurrentBlock().Number())
	}
	if err := s.onBlocks(p, run[1:]); err != nil || chain.CurrentBlock().Hash() != src.CurrentBlock().Hash() {
		t.Fatalf("remaining bodies: %v head %d", err, chain.CurrentBlock().Number())
	}
	if s.syncBannedLocked(p) {
		t.Fatal("honest peer banned")
	}
}

func TestSyncBansBadHeadersAndBodies(t *testing.T) {
	s, chain := limitsServer(t, "")
	src := sourceChain(t, chain, 3)
	hs, cert := src.SyncHeaders(1)

	// Forged certificate: banned, and the ban survives reconnecting (a new
	// Peer for the same address).
	p, _ := testPeer()
	p.head.Store(3)
	forged := &types.CommitCert{Height: cert.Height, BlockHash: cert.BlockHash,
		Sigs: []types.CommitSig{{Index: 0, Sig: append([]byte{0}, cert.Sigs[0].Sig[1:]...)}}}
	s.sync.peer, s.sync.phase = p, syncHeaders
	if err := s.onHeaders(p, &headersMsg{Headers: hs, Cert: forged}); !errors.Is(err, errProtocol) {
		t.Fatalf("forged certificate: %v", err)
	}
	again, _ := testPeer()
	if !s.syncBannedLocked(again) {
		t.Fatal("ban lifted by reconnecting")
	}
	delete(s.sync.bans, syncKey(again))

	// Unlinked headers: banned.
	bad := []*types.Header{hs[0], hs[2]}
	s.sync.peer, s.sync.phase = p, syncHeaders
	if err := s.onHeaders(p, &headersMsg{Headers: bad, Cert: cert}); !errors.Is(err, errProtocol) {
		t.Fatalf("unlinked headers: %v", err)
	}
	delete(s.sync.bans, syncKey(p))

	// Valid headers, then a body that does not match them: banned, nothing
	// imported, nothing kept in memory.
	s.sync.peer, s.sync.phase = p, syncHeaders
	if err := s.onHeaders(p, &headersMsg{Headers: hs, Cert: cert}); err != nil {
		t.Fatal(err)
	}
	fake := types.NewBlock(&types.Header{Number: 1, ParentHash: chain.CurrentBlock().Hash()}, nil)
	if err := s.onBlocks(p, []types.BlockAndCert{{Block: fake}}); !errors.Is(err, errProtocol) {
		t.Fatalf("mismatching body: %v", err)
	}
	if chain.CurrentBlock().Number() != 0 || s.sync.target != nil || !s.syncBannedLocked(p) {
		t.Fatal("mismatching body imported, kept, or not punished")
	}
}

// A sync peer that does not answer before the deadline is banned from
// serving sync, so a fake Status cannot hold the sync slot forever.
func TestSyncPeerTimeoutBans(t *testing.T) {
	s, _ := limitsServer(t, "")
	liar, _ := testPeer()
	liar.head.Store(1_000_000)
	s.sync.mu.Lock()
	s.sync.peer, s.sync.phase, s.sync.deadline = liar, syncHeaders, time.Now().Add(-time.Second)
	s.sync.mu.Unlock()
	s.syncWith(liar)
	s.sync.mu.Lock()
	defer s.sync.mu.Unlock()
	if !s.syncBannedLocked(liar) {
		t.Fatal("timed-out sync peer not banned")
	}
	if q := s.pickSyncPeerLocked(1); q == liar {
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
