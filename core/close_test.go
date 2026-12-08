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

// A block or sync run whose certificate is forged, or that does not extend
// the head, must be rejected before any transaction signature is checked
// (each costs ~1.4 ms; a 4 MB block holds ~500): otherwise any public peer
// could make a node burn CPU with garbage blocks.
func TestNoTxVerificationBeforeCertificate(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128s, 2)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val, alice.Address()))
	var verified int
	preverifyHook = func(n int) { verified += n }
	defer func() { preverifyHook = nil }()

	txs := []*types.Transaction{transfer(t, alice, 0, common.Address{9}, big.NewInt(1))}
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, txs, val)
	if err != nil {
		t.Fatal(err)
	}
	fresh := func() *types.Block { // as received from the network: nothing cached
		enc, _ := rlp.EncodeToBytes(res.Block)
		b := new(types.Block)
		rlp.DecodeBytes(enc, b)
		return b
	}
	good := certify(t, bc, res.Block, val)
	forged := &types.CommitCert{Height: good.Height, Round: good.Round, BlockHash: good.BlockHash,
		Sigs: []types.CommitSig{{Index: 0, Sig: append([]byte{0}, good.Sigs[0].Sig[1:]...)}}}

	if err := bc.InsertBlock(fresh(), forged); err == nil {
		t.Fatal("forged certificate accepted")
	}
	if _, err := bc.InsertChain([]types.BlockAndCert{{Block: fresh(), Cert: forged}}); err == nil {
		t.Fatal("run with forged certificate accepted")
	}
	// A run that does not start at the head (gap) and one with a broken link.
	gap := types.NewBlock(&types.Header{Number: 2, ParentHash: res.Block.Hash()}, txs)
	if _, err := bc.InsertChain([]types.BlockAndCert{{Block: gap, Cert: forged}}); err == nil {
		t.Fatal("non-contiguous run accepted")
	}
	stray := types.NewBlock(&types.Header{Number: 1, ParentHash: common.Hash{1}}, txs)
	if err := bc.InsertBlock(stray, forged); err == nil {
		t.Fatal("block not extending the head accepted")
	}
	if verified != 0 {
		t.Fatalf("%d transaction signatures checked for blocks that were rejected anyway", verified)
	}
	// With a valid certificate the transactions are verified, once.
	if err := bc.InsertBlock(fresh(), good); err != nil {
		t.Fatal(err)
	}
	if verified != len(txs) {
		t.Fatalf("valid block: %d signatures pre-verified, want %d", verified, len(txs))
	}
}

// A block executes without the chain lock held: readers that take the lock
// (validator set lookups, block building, eth_call) are not blocked while a
// block's transactions run. And committing a block the engine already
// validated does not execute it a second time.
func TestExecutionOutsideLockAndReuse(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val, alice.Address()))
	txs := []*types.Transaction{transfer(t, alice, 0, common.Address{9}, big.NewInt(1))}
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, txs, val)
	if err != nil {
		t.Fatal(err)
	}
	cert := certify(t, bc, res.Block, val)

	// 1. Readers proceed while the block executes.
	inside, release := make(chan struct{}), make(chan struct{})
	executeHook = func() { close(inside); <-release }
	done := make(chan error, 1)
	go func() { done <- bc.InsertBlock(res.Block, cert) }()
	<-inside
	read := make(chan struct{})
	go func() {
		bc.ValidatorSetAt(1)
		bc.PendingValidatorChanges()
		bc.Call(CallMsg{To: &common.Address{9}}, nil)
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(2 * time.Second):
		t.Fatal("readers blocked while a block executes")
	}
	executeHook = nil
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// 2. Validate, then commit: one execution in total.
	res2, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, val)
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	executeHook = func() { runs++ }
	defer func() { executeHook = nil }()
	if err := bc.ValidateProposal(res2.Block); err != nil {
		t.Fatal(err)
	}
	if err := bc.InsertBlock(res2.Block, certify(t, bc, res2.Block, val)); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("block executed %d times, want 1 (validation reused at commit)", runs)
	}
	if bc.CurrentBlock().Hash() != res2.Block.Hash() {
		t.Fatal("head not advanced")
	}
}

// A proposal is checked (header, seal) before its transactions' signatures;
// and when signatures are checked, the first invalid one stops the rest.
// A Byzantine proposer must not make every validator verify ~500 garbage
// signatures.
func TestProposalChecksBeforeSignatures(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128s, 2)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val, alice.Address()))
	var verified int
	preverifyHook = func(n int) { verified += n }
	defer func() { preverifyHook = nil }()

	// Garbage-signed transactions (right sizes, wrong signatures).
	good := transfer(t, alice, 0, common.Address{9}, big.NewInt(1))
	pub := alice.Public()
	var junk []*types.Transaction
	for i := 0; i < 64; i++ {
		junk = append(junk, types.NewTx(types.TxData{ChainID: bc.Config().ChainID, Nonce: uint64(i), GasPrice: gwei,
			Gas: good.Gas(), To: &common.Address{9}, Value: big.NewInt(1), Alg: uint8(pub.Alg), PubKey: pub.Bytes,
			Sig: make([]byte, len(good.Signature()))}))
	}
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, val)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := types.SealBlock(types.NewBlock(res.Block.Header(), junk), val) // valid header + seal
	if err != nil {
		t.Fatal(err)
	}
	// 1. Invalid seal: rejected before any transaction signature.
	badSeal := sealed.WithSeal(types.Seal{Alg: sealed.Seal().Alg, PubKey: sealed.Seal().PubKey, Sig: make([]byte, len(sealed.Seal().Sig))})
	if err := bc.ValidateProposal(badSeal); err == nil {
		t.Fatal("bad seal accepted")
	}
	if verified != 0 {
		t.Fatalf("%d signatures checked for a proposal with an invalid seal", verified)
	}
	// 2. Valid seal, garbage transactions: stops at the first bad signature.
	if err := bc.ValidateProposal(sealed); err == nil {
		t.Fatal("garbage transactions accepted")
	}
	if verified == 0 || verified >= len(junk) {
		t.Fatalf("checked %d of %d garbage signatures, want the first few only", verified, len(junk))
	}
}

// Close waits for a block being executed outside the chain lock instead of
// closing the database under it.
func TestCloseWaitsForExecution(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val))
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, val)
	if err != nil {
		t.Fatal(err)
	}
	cert := certify(t, bc, res.Block, val)
	inside, release := make(chan struct{}), make(chan struct{})
	executeHook = func() { close(inside); <-release }
	defer func() { executeHook = nil }()
	inserted := make(chan error, 1)
	go func() { inserted <- bc.InsertBlock(res.Block, cert) }()
	<-inside
	closed := make(chan struct{})
	go func() { bc.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a block was executing")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	<-closed
	if err := <-inserted; err != nil && !errors.Is(err, ErrChainClosed) {
		t.Fatalf("insert: %v", err)
	}
}
