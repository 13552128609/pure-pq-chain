package core

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// After Close, insertions fail cleanly instead of writing to a closed store
// (a network handler may still be running when the node shuts down).
func TestInsertAfterClose(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, testGenesis(val))
	if err != nil {
		t.Fatal(err)
	}
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, val)
	if err != nil {
		t.Fatal(err)
	}
	cert := certify(t, bc, res.Block, val)
	if err := bc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := bc.InsertBlock(res.Block, cert); !errors.Is(err, ErrChainClosed) {
		t.Fatalf("InsertBlock after Close: %v", err)
	}
	if _, err := bc.InsertChain([]types.BlockAndCert{{Block: res.Block, Cert: cert}}); !errors.Is(err, ErrChainClosed) {
		t.Fatalf("InsertChain after Close: %v", err)
	}
}

// Reading the head never waits for the chain's write lock.
func TestCurrentBlockIsLockFree(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val))
	bc.mu.Lock() // as during a long InsertChain
	done := make(chan *types.Block, 1)
	go func() { done <- bc.CurrentBlock() }()
	select {
	case b := <-done:
		if b == nil || b.Number() != 0 {
			t.Fatal("wrong head")
		}
	case <-time.After(time.Second):
		t.Fatal("CurrentBlock blocked on the write lock")
	}
	bc.mu.Unlock()
}

// preverifyTxs checks every signature up front (in parallel, outside the
// lock), so the checks made during execution hit the cache.
func TestPreverifyTxs(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128s, 2)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val, alice.Address()))
	var txs []*types.Transaction
	for n := uint64(0); n < 6; n++ {
		txs = append(txs, transfer(t, alice, n, common.Address{9}, big.NewInt(1)))
	}
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, txs, val)
	if err != nil {
		t.Fatal(err)
	}
	// A block as it arrives from the network: freshly decoded, nothing cached.
	enc, _ := rlp.EncodeToBytes(res.Block)
	fresh := new(types.Block)
	if err := rlp.DecodeBytes(enc, fresh); err != nil {
		t.Fatal(err)
	}
	bc.preverifyTxs(fresh)
	start := time.Now()
	for _, tx := range fresh.Transactions() {
		if _, err := tx.Verify(bc.Config().ChainID); err != nil {
			t.Fatal(err)
		}
	}
	// 6 uncached 128s verifications take > 8 ms; cached ones microseconds.
	if d := time.Since(start); d > 3*time.Millisecond {
		t.Fatalf("verifications after preverify took %s: not cached", d)
	}
	if err := bc.InsertBlock(fresh, certify(t, bc, fresh, val)); err != nil {
		t.Fatal(err)
	}
}
