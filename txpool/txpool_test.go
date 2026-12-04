package txpool

import (
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

var gwei = big.NewInt(1e9)

func key(t *testing.T, b byte) *pq.PrivateKey {
	seed := make([]byte, 32)
	seed[0] = b
	k, err := pq.KeyFromSeed(pq.AlgSLHDSASHAKE128f, seed)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func tx(t *testing.T, k *pq.PrivateKey, nonce uint64, price *big.Int) *types.Transaction {
	to := common.Address{9}
	s, err := types.SignTx(types.NewTx(types.TxData{
		ChainID: big.NewInt(7777), Nonce: nonce, GasPrice: price, Gas: core.IntrinsicGas(nil), To: &to, Value: big.NewInt(1),
	}), k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setup(t *testing.T, funded ...*pq.PrivateKey) (*core.BlockChain, *Pool, *pq.PrivateKey) {
	val := key(t, 1)
	pub := val.Public()
	g := &core.Genesis{
		ChainID: 7777, Timestamp: 1, GasLimit: 30_000_000, BlockPeriod: 1,
		MinGasPrice: (*math.HexOrDecimal256)(gwei),
		Validators:  []core.Validator{{Address: val.Address(), Alg: pub.Alg.String(), PubKey: hex.EncodeToString(pub.Bytes), NodeID: common.Address{0xee}}},
		Alloc:       map[common.Address]core.GenesisAccount{},
	}
	for _, k := range funded {
		g.Alloc[k.Address()] = core.GenesisAccount{Balance: (*math.HexOrDecimal256)(big.NewInt(1e18))}
	}
	db, _ := core.OpenDatabase("")
	bc, err := core.NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	return bc, New(bc), val
}

func TestPoolOrderingAndRules(t *testing.T) {
	a, b, poor := key(t, 2), key(t, 3), key(t, 4)
	bc, p, val := setup(t, a, b)

	low := gwei
	high := new(big.Int).Mul(gwei, big.NewInt(5))
	for _, x := range []*types.Transaction{tx(t, a, 1, low), tx(t, a, 0, low), tx(t, b, 0, high), tx(t, a, 3, low)} {
		if err := p.Add(x); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Add(tx(t, a, 0, low)); !errors.Is(err, ErrKnown) && !errors.Is(err, ErrUnderpriced) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := p.Add(tx(t, poor, 0, low)); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("unfunded: %v", err)
	}
	if err := p.Add(tx(t, a, 200, low)); !errors.Is(err, ErrNonceGap) {
		t.Fatalf("gap: %v", err)
	}
	// Pending: b0 (highest price) first, then a0, a1; a3 is gapped.
	pend := p.Pending()
	if len(pend) != 3 || pend[0].From() != b.Address() || pend[1].Nonce() != 0 || pend[2].Nonce() != 1 {
		t.Fatalf("bad pending order: %d txs", len(pend))
	}
	if n, _ := p.PendingNonce(a.Address()); n != 2 {
		t.Fatalf("pending nonce %d", n)
	}
	// Replacement needs +10%.
	if err := p.Add(tx(t, a, 1, new(big.Int).Mul(gwei, big.NewInt(2)))); err != nil {
		t.Fatalf("replacement: %v", err)
	}

	// Mine pending, pool must drop included txs.
	parent := bc.CurrentBlock()
	res, err := bc.BuildBlock(parent.Time()+1, p.Pending(), val)
	if err != nil {
		t.Fatal(err)
	}
	blk := res.Block
	sig, _ := val.Sign(types.DomainVote, types.VoteSignBytes(big.NewInt(7777), types.Precommit, blk.Number(), 0, blk.Hash()))
	cert := &types.CommitCert{Height: blk.Number(), BlockHash: blk.Hash(), Sigs: []types.CommitSig{{Index: 0, Sig: sig}}}
	if err := bc.InsertBlock(blk, cert); err != nil {
		t.Fatal(err)
	}
	p.Reset()
	if p.Count() != 1 { // only the gapped a3 remains
		t.Fatalf("pool count %d after block", p.Count())
	}
	if err := p.Add(tx(t, a, 0, low)); !errors.Is(err, core.ErrNonceTooLow) {
		t.Fatalf("stale nonce: %v", err)
	}
}
