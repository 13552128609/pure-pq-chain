package p2p_test

import (
	"bytes"
	"encoding/hex"
	"log/slog"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/node"
	"github.com/wanchain/pure-pq-chain/p2p"
)

func key(t *testing.T, alg pq.Alg, b byte) *pq.PrivateKey {
	k, err := pq.KeyFromSeed(alg, bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d * timeScale)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func startNode(t *testing.T, g *core.Genesis, val *pq.PrivateKey, pc *p2p.Config, name string) *node.Node {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})).With("node", name)
	n, err := node.New(node.Config{Genesis: g, ValidatorKey: val, Logger: log, P2P: pc})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Stop)
	return n
}

// Topology:  validator <=PSK/AES-GCM=> sentry <=public plaintext=> follower
// plus a late joiner that syncs history from the sentry.
func TestNetworkSyncAndTxPropagation(t *testing.T) {
	val := key(t, pq.AlgSLHDSASHAKE128f, 1)
	user := key(t, pq.AlgSLHDSASHAKE128f, 2)
	valNode, sentryNode := key(t, p2p.NodeKeyAlg, 10), key(t, p2p.NodeKeyAlg, 11)
	psk := bytes.Repeat([]byte{7}, 32)

	pub := val.Public()
	g := &core.Genesis{
		ChainID: 7777, Timestamp: uint64(time.Now().Unix()) - 1, GasLimit: 30_000_000, BlockPeriod: 1,
		MinGasPrice: (*math.HexOrDecimal256)(big.NewInt(1e9)),
		Validators:  []core.Validator{{Address: val.Address(), Alg: pub.Alg.String(), PubKey: hex.EncodeToString(pub.Bytes), NodeID: valNode.Address()}},
		Alloc:       map[common.Address]core.GenesisAccount{user.Address(): {Balance: (*math.HexOrDecimal256)(big.NewInt(1e18))}},
	}

	// Validator: only accepts the sentry over a trusted link.
	v := startNode(t, g, val, &p2p.Config{ListenAddr: "127.0.0.1:0", NodeKey: valNode, PSK: psk,
		TrustedIDs: []p2p.NodeID{sentryNode.Address()}, StatusPeriod: time.Second}, "validator")
	// Sentry: trusted link up to the validator, public listener for everyone else.
	s := startNode(t, g, nil, &p2p.Config{ListenAddr: "127.0.0.1:0", NodeKey: sentryNode, PSK: psk,
		StaticPeers:  []p2p.StaticPeer{{Addr: v.P2P.ListenAddr(), Trusted: true, ID: valNode.Address()}},
		StatusPeriod: time.Second}, "sentry")
	// Follower: public link to the sentry only.
	f := startNode(t, g, nil, &p2p.Config{ListenAddr: "127.0.0.1:0",
		StaticPeers: []p2p.StaticPeer{{Addr: s.P2P.ListenAddr()}}, StatusPeriod: time.Second}, "follower")

	waitFor(t, "trusted link", 10*time.Second, func() bool {
		for _, p := range v.P2P.Peers() {
			if p.Trusted() && p.ID() == sentryNode.Address() {
				return true
			}
		}
		return false
	})
	waitFor(t, "follower to sync", 15*time.Second, func() bool { return f.Chain.CurrentBlock().Number() >= 2 })

	// A transaction submitted at the follower must travel follower -> sentry
	// -> validator, get mined, and the block must come back to the follower.
	to := common.Address{0xbb}
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: big.NewInt(7777), GasPrice: big.NewInt(1e9),
		Gas: core.IntrinsicGas(nil), To: &to, Value: big.NewInt(12345)}), user)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Pool.Add(tx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tx mined and synced to follower", 20*time.Second, func() bool { return f.Chain.GetReceipt(tx.Hash()) != nil })
	st, _ := f.Chain.State()
	if st.GetBalance(to).Uint64() != 12345 {
		t.Fatal("follower state wrong")
	}
	if v.Chain.GetReceipt(tx.Hash()) == nil {
		t.Fatal("validator missing tx")
	}

	// Late joiner downloads the whole history.
	time.Sleep(2 * time.Second * timeScale)
	l := startNode(t, g, nil, &p2p.Config{ListenAddr: "", StaticPeers: []p2p.StaticPeer{{Addr: s.P2P.ListenAddr()}},
		StatusPeriod: time.Second}, "late")
	target := v.Chain.CurrentBlock().Number()
	waitFor(t, "late joiner sync", 20*time.Second, func() bool { return l.Chain.CurrentBlock().Number() >= target })
	if l.Chain.GetBlockByNumber(target).Hash() != v.Chain.GetBlockByNumber(target).Hash() {
		t.Fatal("late joiner on a different chain")
	}

	// A node without the PSK cannot open a trusted link to the validator.
	intruder := key(t, p2p.NodeKeyAlg, 12)
	startNode(t, g, nil, &p2p.Config{NodeKey: intruder, PSK: bytes.Repeat([]byte{8}, 32),
		StaticPeers: []p2p.StaticPeer{{Addr: v.P2P.ListenAddr(), Trusted: true, ID: valNode.Address()}}}, "intruder")
	time.Sleep(2 * time.Second)
	for _, p := range v.P2P.Peers() {
		if p.ID() == intruder.Address() {
			t.Fatal("intruder connected to validator")
		}
	}
}

// A node that syncs from scratch through a pruned peer must fall back to an
// archive peer for the history the pruned peer has expired.
func TestSyncFallsBackToArchivePeer(t *testing.T) {
	old := core.MinHistoryRetention
	core.MinHistoryRetention = 3
	defer func() { core.MinHistoryRetention = old }()

	val := key(t, pq.AlgSLHDSASHAKE128f, 1)
	pub := val.Public()
	valNode := key(t, p2p.NodeKeyAlg, 10)
	g := &core.Genesis{
		ChainID: 7777, Timestamp: uint64(time.Now().Unix()) - 1, GasLimit: 30_000_000, BlockPeriod: 1,
		MinGasPrice: (*math.HexOrDecimal256)(big.NewInt(1e9)),
		Validators:  []core.Validator{{Address: val.Address(), Alg: pub.Alg.String(), PubKey: hex.EncodeToString(pub.Bytes), NodeID: valNode.Address()}},
	}
	archive := startNode(t, g, val, &p2p.Config{ListenAddr: "127.0.0.1:0", NodeKey: valNode, StatusPeriod: time.Second}, "archive")
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	pn, err := node.New(node.Config{Genesis: g, Logger: log.With("node", "pruned"), HistoryRetention: 3,
		P2P: &p2p.Config{ListenAddr: "127.0.0.1:0", StaticPeers: []p2p.StaticPeer{{Addr: archive.P2P.ListenAddr()}}, StatusPeriod: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if err := pn.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pn.Stop)
	waitFor(t, "pruned node to expire history", 30*time.Second*timeScale, func() bool { return pn.Chain.OldestAvailable() > 2 })

	// The fresh node connects to the pruned node first, and to the archive node.
	fresh := startNode(t, g, nil, &p2p.Config{StatusPeriod: time.Second,
		StaticPeers: []p2p.StaticPeer{{Addr: pn.P2P.ListenAddr()}, {Addr: archive.P2P.ListenAddr()}}}, "fresh")
	target := archive.Chain.CurrentBlock().Number()
	waitFor(t, "fresh node to sync full history", 30*time.Second*timeScale, func() bool { return fresh.Chain.CurrentBlock().Number() >= target })
	if fresh.Chain.GetBlockByNumber(1) == nil || fresh.Chain.GetBlockByNumber(1).Hash() != archive.Chain.GetBlockByNumber(1).Hash() {
		t.Fatal("fresh node did not get block 1 from the archive node")
	}
	if pn.Chain.GetBlockByNumber(1) != nil {
		t.Fatal("pruned node still has block 1")
	}
}
