package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func valsetTx(t *testing.T, bc *BlockChain, payer *pq.PrivateKey, nonce uint64, ch *types.ValidatorChange) *types.Transaction {
	data, _ := rlp.EncodeToBytes(ch)
	to := types.ValidatorSysAddress
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: bc.Config().ChainID, Nonce: nonce, GasPrice: gwei,
		Gas: IntrinsicGas(data), To: &to, Data: data}), payer)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func approve(t *testing.T, bc *BlockChain, ch *types.ValidatorChange, keys ...*pq.PrivateKey) {
	for _, k := range keys {
		sig, err := k.Sign(types.DomainValset, ch.SignBytes(bc.Config().ChainID))
		if err != nil {
			t.Fatal(err)
		}
		ch.Approvals = append(ch.Approvals, types.ValsetApproval{Signer: k.Address(), Sig: sig})
	}
}

func record(k *pq.PrivateKey) types.ValidatorRecord {
	r, _ := genVal(k).Record()
	return r
}

// Epoch length 4: validator changes accepted in epoch e take effect at block 4(e+1)+1.
func TestValidatorSetChangeAcrossEpochs(t *testing.T) {
	v := []*pq.PrivateKey{seedKey(t, pq.AlgSLHDSASHAKE128f, 1), seedKey(t, pq.AlgSLHDSASHAKE128f, 2),
		seedKey(t, pq.AlgSLHDSASHAKE128f, 3), seedKey(t, pq.AlgSLHDSASHAKE128f, 4)}
	v5 := seedKey(t, pq.AlgSLHDSASHAKE128f, 5)
	payer := seedKey(t, pq.AlgSLHDSASHAKE128f, 9)
	g := testGenesis(v[0], payer.Address())
	g.EpochLength = 4
	g.Validators = []Validator{genVal(v[0]), genVal(v[1]), genVal(v[2]), genVal(v[3])}
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	if q := bc.CurrentValidators().Quorum(); q != 3 {
		t.Fatalf("quorum of 4 = %d, want 3", q)
	}

	add := &types.ValidatorChange{Op: types.ValsetAdd, Validator: record(v5), Epoch: 0}
	// Only 2 approvals: below quorum, must be rejected by the block builder.
	weak := *add
	approve(t, bc, &weak, v[0], v[1])
	res, _ := bc.BuildBlock(bc.CurrentBlock().Time()+1, []*types.Transaction{valsetTx(t, bc, payer, 0, &weak)}, v[0])
	if len(res.Block.Transactions()) != 0 {
		t.Fatal("change with 2/4 approvals was included")
	}
	// Approval from a non-validator does not count.
	fake := *add
	approve(t, bc, &fake, v[0], v[1], v5)
	res, _ = bc.BuildBlock(bc.CurrentBlock().Time()+1, []*types.Transaction{valsetTx(t, bc, payer, 0, &fake)}, v[0])
	if len(res.Block.Transactions()) != 0 {
		t.Fatal("approval from non-validator counted")
	}
	// Wrong epoch (replay protection).
	stale := &types.ValidatorChange{Op: types.ValsetAdd, Validator: record(v5), Epoch: 7}
	approve(t, bc, stale, v[0], v[1], v[2])
	res, _ = bc.BuildBlock(bc.CurrentBlock().Time()+1, []*types.Transaction{valsetTx(t, bc, payer, 0, stale)}, v[0])
	if len(res.Block.Transactions()) != 0 {
		t.Fatal("change for another epoch included")
	}

	// Proper change: 3 of 4 approvals, included in block 1.
	approve(t, bc, add, v[0], v[1], v[2])
	b1 := produce(t, bc, v[0], []*types.Transaction{valsetTx(t, bc, payer, 0, add)}, v[0], v[1], v[2])
	if len(b1.Transactions()) != 1 {
		t.Fatal("valid change not included")
	}
	if len(bc.PendingValidatorChanges()) != 1 {
		t.Fatal("change not pending")
	}
	// Still 4 validators until the epoch ends.
	for bc.CurrentBlock().Number() < 4 {
		produce(t, bc, v[1], nil, v[0], v[1], v[2])
	}
	vs := bc.CurrentValidators()
	if vs.Size() != 5 || !vs.Contains(v5.Address()) || vs.Quorum() != 4 {
		t.Fatalf("epoch 1 set: size %d quorum %d", vs.Size(), vs.Quorum())
	}
	if len(bc.PendingValidatorChanges()) != 0 {
		t.Fatal("pending not cleared at epoch end")
	}
	// Block 5 now needs 4 of 5: 3 old signatures are no longer enough.
	res, _ = bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, v5)
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, v[0], v[1], v[2])); err == nil {
		t.Fatal("3/5 certificate accepted")
	}
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, v[0], v[1], v[2], v5)); err != nil {
		t.Fatal(err)
	}

	// Remove v[0] during epoch 1, approved by 4 of 5.
	rm := &types.ValidatorChange{Op: types.ValsetRemove, Validator: types.ValidatorRecord{Address: v[0].Address()}, Epoch: 1}
	approve(t, bc, rm, v[1], v[2], v[3], v5)
	produce(t, bc, v5, []*types.Transaction{valsetTx(t, bc, payer, 1, rm)}, v[1], v[2], v[3], v5)
	for bc.CurrentBlock().Number() < 8 {
		produce(t, bc, v[1], nil, v[1], v[2], v[3], v5)
	}
	vs = bc.CurrentValidators()
	if vs.Size() != 4 || vs.Contains(v[0].Address()) {
		t.Fatal("v0 not removed at epoch 2")
	}
	// Removed validator can no longer contribute to a certificate.
	res, _ = bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, v[1])
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, v[0], v[1], v[2])); err == nil {
		t.Fatal("removed validator's signature accepted")
	}
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, v[1], v[2], v[3])); err != nil {
		t.Fatal(err)
	}

	// Certificate pruning: epoch ends (4, 8) and the newest LateCommitWindow+1
	// are kept, the others are gone.
	head := bc.CurrentBlock().Number()
	for n := uint64(1); n <= head; n++ {
		kept := bc.GetCommitCert(n) != nil
		want := n == 4 || n == 8 || n+LateCommitWindow >= head
		if kept != want {
			t.Fatalf("block %d: cert kept=%v want %v", n, kept, want)
		}
	}

	// A fresh node syncs the whole history, across both validator changes,
	// using only the surviving certificates.
	db2, _ := OpenDatabase("")
	bc2, err := NewBlockChain(db2, g)
	if err != nil {
		t.Fatal(err)
	}
	for bc2.CurrentBlock().Number() < head {
		run := bc.SyncRange(bc2.CurrentBlock().Number()+1, 8<<20)
		if _, err := bc2.InsertChain(run); err != nil {
			t.Fatalf("sync from %d: %v", bc2.CurrentBlock().Number()+1, err)
		}
	}
	if bc2.CurrentBlock().Hash() != bc.CurrentBlock().Hash() || bc2.CurrentValidators().Hash() != bc.CurrentValidators().Hash() {
		t.Fatal("synced node diverged")
	}

	// Tampering with a pruned block in a sync run breaks the parent link.
	db3, _ := OpenDatabase("")
	bc3, _ := NewBlockChain(db3, g)
	run := bc.SyncRange(1, 8<<20)
	h := run[1].Block.Header()
	h.Extra = []byte("evil")
	evil, _ := types.SealBlock(types.NewBlock(h, run[1].Block.Transactions()), v[1])
	run[1] = types.BlockAndCert{Block: evil}
	if _, err := bc3.InsertChain(run); err == nil {
		t.Fatal("tampered sync run accepted")
	}
	_ = common.Address{}
	_ = big.NewInt
}
