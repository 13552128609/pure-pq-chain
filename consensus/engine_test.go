package consensus

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/txpool"
)

func seedKey(t testing.TB, b byte) *pq.PrivateKey {
	k, err := pq.KeyFromSeed(pq.AlgSLHDSASHAKE128f, bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func genesisFor(keys []*pq.PrivateKey, funded common.Address) *core.Genesis {
	g := &core.Genesis{
		ChainID: 99, Timestamp: uint64(time.Now().Unix()) - 1, GasLimit: 30_000_000, BlockPeriod: 1, EpochLength: 1000,
		MinGasPrice: (*math.HexOrDecimal256)(big.NewInt(1)),
		Alloc:       map[common.Address]core.GenesisAccount{funded: {Balance: (*math.HexOrDecimal256)(big.NewInt(1e18))}},
	}
	for i, k := range keys {
		pub := k.Public()
		g.Validators = append(g.Validators, core.Validator{Address: k.Address(), Alg: pub.Alg.String(),
			PubKey: hex.EncodeToString(pub.Bytes), NodeID: common.Address{0xee, byte(i)}})
	}
	return g
}

type testNode struct {
	chain  *core.BlockChain
	pool   *txpool.Pool
	engine *Engine
	cancel context.CancelFunc

	// for restarts (restart_test.go)
	mu        sync.Mutex // guards engine against the bus goroutines
	key       *pq.PrivateKey
	signPath  string
	newEngine func(*Signer) *Engine
}

func (n *testNode) eng() *Engine {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.engine
}

// bus delivers every broadcast to all other running engines.
type bus struct {
	mu    sync.Mutex
	nodes []*testNode
}

func (b *bus) send(from *testNode, msg interface{}) {
	b.mu.Lock()
	nodes := append([]*testNode(nil), b.nodes...)
	b.mu.Unlock()
	for _, n := range nodes {
		e := n.eng()
		if n == from || e == nil {
			continue
		}
		go func(e *Engine) {
			switch m := msg.(type) {
			case *types.Proposal:
				e.AddProposal(m)
			case *types.Vote:
				e.AddVote(m)
			}
		}(e)
	}
}

func startNet(t *testing.T, keys []*pq.PrivateKey, online []bool, funded common.Address) []*testNode {
	return startNetWith(t, keys, online, funded, nil)
}

// startNetWith is startNet with given sign-state files (nil or "" entries:
// a fresh file in a temp dir), so a test can pre-seed what each validator
// signed before a simulated restart.
func startNetWith(t *testing.T, keys []*pq.PrivateKey, online []bool, funded common.Address, signPaths []string) []*testNode {
	g := genesisFor(keys, funded)
	b := &bus{}
	var nodes []*testNode
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	for i, k := range keys {
		db, _ := core.OpenDatabase("")
		chain, err := core.NewBlockChain(db, g)
		if err != nil {
			t.Fatal(err)
		}
		n := &testNode{chain: chain, pool: txpool.New(chain), key: k}
		nodes = append(nodes, n)
		if !online[i] {
			continue
		}
		n.signPath = filepath.Join(t.TempDir(), "signstate.json")
		if i < len(signPaths) && signPaths[i] != "" {
			n.signPath = signPaths[i]
		}
		signer, err := NewSigner(k, chain.Config().ChainID, n.signPath)
		if err != nil {
			t.Fatal(err)
		}
		node, logger := n, log.With("v", i)
		n.newEngine = func(s *Signer) *Engine {
			return New(Config{Chain: chain, Pool: node.pool, Signer: s, Logger: logger,
				TimeoutPropose: timeScale * 800 * time.Millisecond, TimeoutVote: timeScale * 300 * time.Millisecond,
				TimeoutDelta: timeScale * 300 * time.Millisecond, Rebroadcast: timeScale * 500 * time.Millisecond,
				Broadcast: func(m interface{}) { b.send(node, m) }})
		}
		n.engine = n.newEngine(signer)
	}
	b.nodes = nodes
	for _, n := range nodes {
		if n.engine != nil {
			ctx, cancel := context.WithCancel(context.Background())
			n.cancel = cancel
			go n.engine.Run(ctx)
			t.Cleanup(func() { n.mu.Lock(); c := n.cancel; n.mu.Unlock(); c() })
		}
	}
	return nodes
}

func waitHeight(t *testing.T, nodes []*testNode, h uint64, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d * timeScale)
	for time.Now().Before(deadline) {
		ok := true
		for _, n := range nodes {
			if n.engine != nil && n.chain.CurrentBlock().Number() < h {
				ok = false
			}
		}
		if ok {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	for i, n := range nodes {
		if n.engine != nil {
			t.Logf("node %d head %d status %+v", i, n.chain.CurrentBlock().Number(), n.engine.Status())
		}
	}
	t.Fatalf("timeout waiting for height %d", h)
}

func assertSameChain(t *testing.T, nodes []*testNode, upto uint64) {
	t.Helper()
	var ref *testNode
	for _, n := range nodes {
		if n.engine == nil {
			continue
		}
		if ref == nil {
			ref = n
			continue
		}
		for h := uint64(1); h <= upto; h++ {
			if n.chain.GetBlockByNumber(h).Hash() != ref.chain.GetBlockByNumber(h).Hash() {
				t.Fatalf("FORK at height %d", h)
			}
		}
	}
}

func TestBFTAllOnline(t *testing.T) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	user := seedKey(t, 50)
	nodes := startNet(t, keys, []bool{true, true, true, true}, user.Address())

	to := common.Address{0x77}
	tx, _ := types.SignTx(types.NewTx(types.TxData{ChainID: big.NewInt(99), GasPrice: big.NewInt(1),
		Gas: core.IntrinsicGas(nil), To: &to, Value: big.NewInt(42)}), user)
	for _, n := range nodes { // like gossip: every validator's pool has it
		n.pool.Add(tx)
	}
	waitHeight(t, nodes, 5, 30*time.Second)
	assertSameChain(t, nodes, 5)

	for _, n := range nodes {
		if n.chain.GetReceipt(tx.Hash()) == nil {
			t.Fatal("tx not committed")
		}
	}
	// The head carries a valid certificate of >= 3 of 4 signatures.
	c := nodes[0].chain
	head := c.CurrentBlock()
	cert := c.GetCommitCert(head.Number())
	vs, _ := c.ValidatorSetAt(head.Number())
	if err := vs.VerifyCommit(c.Config().ChainID, head.Number(), head.Hash(), cert); err != nil {
		t.Fatalf("head certificate: %v", err)
	}
	// Non-anchor certificates older than the late-commit window are pruned.
	if c.GetCommitCert(1) != nil && head.Number() > 1+core.LateCommitWindow {
		t.Fatal("certificate of block 1 should have been pruned")
	}
}

func TestBFTOneValidatorOffline(t *testing.T) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	// Validator 2 is offline: whenever it is the proposer, the round must time
	// out and the next proposer takes over. 3 of 4 is still a quorum.
	nodes := startNet(t, keys, []bool{true, true, false, true}, common.Address{1})
	waitHeight(t, nodes, 6, 60*time.Second)
	assertSameChain(t, nodes, 6)
	roundChanges := 0
	for h := uint64(1); h <= 6; h++ {
		if c := nodes[0].chain.GetCommitCert(h); c != nil && c.Round > 0 {
			roundChanges++
		}
	}
	t.Logf("blocks committed after a round change (incl. pruned certs not counted): %d", roundChanges)
}

func TestBFTNoQuorumNoProgress(t *testing.T) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	nodes := startNet(t, keys, []bool{true, true, false, false}, common.Address{1})
	time.Sleep(6 * time.Second)
	for i, n := range nodes {
		if n.chain.CurrentBlock().Number() != 0 {
			t.Fatalf("node %d committed without quorum", i)
		}
	}
}

func TestSignerRefusesDoubleSign(t *testing.T) {
	k := seedKey(t, 1)
	path := filepath.Join(t.TempDir(), "signstate.json")
	s, err := NewSigner(k, big.NewInt(1), path)
	if err != nil {
		t.Fatal(err)
	}
	a, b := common.Hash{1}, common.Hash{2}
	if _, err := s.SignVote(types.Prevote, 10, 0, a); err != nil {
		t.Fatal(err)
	}
	// Same position, different block: refused.
	if _, err := s.SignVote(types.Prevote, 10, 0, b); err == nil {
		t.Fatal("double prevote allowed")
	}
	// Same position, same block: idempotent.
	if _, err := s.SignVote(types.Prevote, 10, 0, a); err != nil {
		t.Fatalf("idempotent re-sign refused: %v", err)
	}
	if _, err := s.SignVote(types.Precommit, 10, 0, a); err != nil {
		t.Fatal(err)
	}
	// Regression to an earlier step / height: refused.
	if _, err := s.SignVote(types.Prevote, 10, 0, a); err == nil {
		t.Fatal("step regression allowed")
	}
	if _, err := s.SignVote(types.Precommit, 9, 5, a); err == nil {
		t.Fatal("height regression allowed")
	}
	// Restart from disk: the high-water mark survives a crash.
	s2, err := NewSigner(k, big.NewInt(1), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.SignVote(types.Precommit, 10, 0, b); err == nil {
		t.Fatal("double precommit allowed after restart")
	}
	if _, err := s2.SignVote(types.Prevote, 10, 1, b); err != nil {
		t.Fatalf("next round refused: %v", err)
	}
}
