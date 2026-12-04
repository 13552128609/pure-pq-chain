package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func TestSealPrunedAndHistoryExpiry(t *testing.T) {
	old := MinHistoryRetention
	MinHistoryRetention = 4
	defer func() { MinHistoryRetention = old }()

	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	g := testGenesis(val, alice.Address())

	db, _ := OpenDatabase("")
	archive, _ := NewBlockChain(db, g)
	db2, _ := OpenDatabase("")
	pruned, _ := NewBlockChain(db2, g)
	if err := pruned.SetHistoryRetention(3); err == nil {
		t.Fatal("retention below the minimum accepted")
	}
	if err := pruned.SetHistoryRetention(4); err != nil {
		t.Fatal(err)
	}

	var txHash common.Hash
	for n := 1; n <= 12; n++ {
		var txs []*types.Transaction
		if n == 2 {
			tx := transfer(t, alice, 0, common.Address{9}, big.NewInt(1))
			txHash = tx.Hash()
			txs = append(txs, tx)
		}
		res, err := archive.BuildBlock(archive.CurrentBlock().Time()+1, txs, val)
		if err != nil {
			t.Fatal(err)
		}
		cert := certify(t, archive, res.Block, val)
		if err := archive.InsertBlock(res.Block, cert); err != nil {
			t.Fatal(err)
		}
		if err := pruned.InsertBlock(res.Block, cert); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Seals are not stored: the block on disk is ~17 KB smaller.
	b5 := archive.GetBlockByNumber(5)
	if len(b5.Seal().Sig) != 0 {
		t.Fatal("seal stored for a committed block")
	}
	enc, _ := rlp.EncodeToBytes(b5)
	if len(enc) > 2000 {
		t.Fatalf("stored empty block is %d bytes, want < 2000 without the seal", len(enc))
	}
	t.Logf("stored empty block without seal: %d bytes (was ~17,030)", len(enc))

	// 2. Pruned node keeps only the newest 4 blocks (+ genesis and the hash index).
	if got := pruned.OldestAvailable(); got != 9 {
		t.Fatalf("oldest available %d, want 9", got)
	}
	for n := uint64(1); n <= 8; n++ {
		if pruned.GetBlockByNumber(n) != nil {
			t.Fatalf("block %d not expired", n)
		}
	}
	for n := uint64(9); n <= 12; n++ {
		if pruned.GetBlockByNumber(n) == nil {
			t.Fatalf("block %d missing", n)
		}
	}
	if pruned.GetBlockByNumber(0) == nil {
		t.Fatal("genesis must be kept")
	}
	if pruned.GetReceipt(txHash) != nil {
		t.Fatal("receipt of expired block still served")
	}
	if archive.GetReceipt(txHash) == nil || archive.GetBlockByNumber(1) == nil {
		t.Fatal("archive node lost history")
	}
	st, _ := pruned.State()
	if st.GetNonce(alice.Address()) != 1 {
		t.Fatal("state must be unaffected by history expiry")
	}
	if pruned.SyncRange(1, 8<<20) != nil {
		t.Fatal("pruned node must not serve expired blocks")
	}

	// 3. A fresh node syncs the seal-less history from the archive node.
	db3, _ := OpenDatabase("")
	fresh, _ := NewBlockChain(db3, g)
	for fresh.CurrentBlock().Number() < 12 {
		if _, err := fresh.InsertChain(archive.SyncRange(fresh.CurrentBlock().Number()+1, 8<<20)); err != nil {
			t.Fatal(err)
		}
	}
	if fresh.CurrentBlock().Hash() != archive.CurrentBlock().Hash() {
		t.Fatal("fresh node diverged")
	}
}
