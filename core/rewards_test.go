package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

var pqc = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

func ether(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), pqc) }

type incEnv struct {
	t     *testing.T
	bc    *BlockChain
	v     []*pq.PrivateKey
	payer *pq.PrivateKey
	nonce uint64
	sys   *pq.PrivateKey // separate sender for system txs, so a dropped one never blocks the transfer
	sysN  uint64
}

// block mines one block proposed by `prop`, certified by `signers`, carrying
// one fee-paying transfer plus extra txs.
func (e *incEnv) block(prop *pq.PrivateKey, signers []*pq.PrivateKey, extra ...*types.Transaction) *types.Block {
	e.t.Helper()
	txs := append([]*types.Transaction{transfer(e.t, e.payer, e.nonce, common.Address{7}, big.NewInt(1))}, extra...)
	e.nonce++
	res, err := e.bc.BuildBlock(e.bc.CurrentBlock().Time()+1, txs, prop)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.bc.InsertBlock(res.Block, certify(e.t, e.bc, res.Block, signers...)); err != nil {
		e.t.Fatal(err)
	}
	return res.Block
}

func (e *incEnv) num(acct common.Address, k common.Hash) *big.Int {
	st, _ := e.bc.State()
	return getNum(st, acct, k)
}

func (e *incEnv) bal(a common.Address) *big.Int {
	st, _ := e.bc.State()
	return st.GetBalance(a).ToBig()
}

func TestValidatorIncentives(t *testing.T) {
	v := []*pq.PrivateKey{seedKey(t, pq.AlgSLHDSASHAKE128f, 1), seedKey(t, pq.AlgSLHDSASHAKE128f, 2),
		seedKey(t, pq.AlgSLHDSASHAKE128f, 3), seedKey(t, pq.AlgSLHDSASHAKE128f, 4)}
	v4 := seedKey(t, pq.AlgSLHDSASHAKE128f, 5)
	payer := seedKey(t, pq.AlgSLHDSASHAKE128f, 9)
	sysPayer := seedKey(t, pq.AlgSLHDSASHAKE128f, 10)
	g := testGenesis(v[0], payer.Address(), sysPayer.Address())
	g.EpochLength = 8
	g.Validators = []Validator{genVal(v[0]), genVal(v[1]), genVal(v[2]), genVal(v[3])}
	g.Rewards = &RewardParams{EpochReward: (*math.HexOrDecimal256)(ether(1)), ValidatorBond: (*math.HexOrDecimal256)(ether(100))}
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	e := &incEnv{t: t, bc: bc, v: v, payer: payer, sys: sysPayer}
	all := v
	three := v[:3]
	fee := new(big.Int).Mul(gwei, big.NewInt(int64(IntrinsicGas(nil))))

	// Genesis bonds minted: 4 x 100 PQC.
	if got := e.bal(types.BondAddress); got.Cmp(ether(400)) != 0 {
		t.Fatalf("bond account %s", got)
	}

	// ---- epoch 0 (blocks 1..8): v3 signs only the certificates of blocks 1..3.
	e.block(v[0], all) // 1
	before := e.bal(v[1].Address())
	e.block(v[1], all) // 2: parent cert had 4/4 signers
	cut4 := new(big.Int).Sub(e.bal(v[1].Address()), before)
	if want := new(big.Int).Add(bps(fee, 1000), bps(fee, 500)); cut4.Cmp(want) != 0 {
		t.Fatalf("proposer cut with 4/4 signers = %s, want %s (10%% + 5%%)", cut4, want)
	}
	e.block(v[2], all)   // 3
	e.block(v[3], three) // 4: cert of 4 has 3 signers
	before = e.bal(v[1].Address())
	e.block(v[1], three) // 5: parent (4) cert had 3/4 signers
	cut3 := new(big.Int).Sub(e.bal(v[1].Address()), before)
	if want := new(big.Int).Add(bps(fee, 1000), new(big.Int).Div(new(big.Int).Mul(bps(fee, 500), big.NewInt(3)), big.NewInt(4))); cut3.Cmp(want) != 0 {
		t.Fatalf("proposer cut with 3/4 signers = %s, want %s", cut3, want)
	}
	if cut3.Cmp(cut4) >= 0 {
		t.Fatal("including fewer signatures must not pay the proposer more")
	}
	e.block(v[2], three) // 6
	e.block(v[0], three) // 7
	poolBefore := e.bal(types.FeePoolAddress)
	e.block(v[1], all) // 8 = epoch end -> settlement (its own cert counts in epoch 1)

	// Participation in epoch 0 is read from blocks 2..8 (7 blocks): v0..v2 7/7, v3 3/7.
	if b := e.num(types.RewardsAddress, blocksKey(0)); b.Int64() != 7 {
		t.Fatalf("blocks counted %s", b)
	}
	pays := make([]*big.Int, 4)
	for i := range v {
		pays[i] = e.num(types.RewardsAddress, lastRewardKey(v[i].Address()))
	}
	if pays[0].Cmp(pays[1]) != 0 || pays[1].Cmp(pays[2]) != 0 || pays[0].Sign() <= 0 {
		t.Fatalf("full participants must get equal shares: %v", pays)
	}
	// Pay is linear in participation (no cliff): v3 gets 3/7 of a full share.
	if want := new(big.Int).Div(new(big.Int).Mul(pays[0], big.NewInt(3)), big.NewInt(7)); new(big.Int).Sub(pays[3], want).CmpAbs(big.NewInt(2)) > 0 {
		t.Fatalf("v3 (3/7 participation) got %s, want ~%s", pays[3], want)
	}
	burned := e.num(types.RewardsAddress, burnedKey())
	// v3's unearned 4/7 is burned, NOT redistributed.
	unearned := new(big.Int).Sub(pays[0], pays[3])
	if d := new(big.Int).Sub(burned, unearned); d.Sign() < 0 || d.Cmp(big.NewInt(8)) >= 0 {
		t.Fatalf("burned %s, want v3's unearned %s (+ rounding dust)", burned, unearned)
	}
	if e.bal(types.FeePoolAddress).Sign() != 0 {
		t.Fatal("pool must be empty after settlement")
	}
	if inact := e.num(types.RewardsAddress, inactiveKey(v[3].Address())); inact.Int64() != 1 {
		t.Fatal("v3 below 50% must be flagged inactive in epoch 0")
	}
	t.Logf("epoch 0: pool before last block %s, each full share %s, burned %s", poolBefore, pays[0], burned)

	// ---- epoch 1 (blocks 9..16): double-sign evidence against v2, add v4.
	e.block(v[0], all) // 9
	vote := func(h common.Hash) types.Vote {
		sig, _ := v[2].Sign(types.DomainVote, types.VoteSignBytes(bc.Config().ChainID, types.Precommit, 9, 0, h))
		return types.Vote{Type: types.Precommit, Height: 9, Round: 0, BlockHash: h, Validator: v[2].Address(), Sig: sig}
	}
	ev := types.DoubleSignEvidence{A: vote(common.Hash{1}), B: vote(common.Hash{2})}
	evTx := sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &ev, nil)
	b10 := e.block(v[1], all, evTx) // 10
	if len(b10.Transactions()) != 2 {
		t.Fatal("valid evidence not included")
	}
	if got := e.num(types.BondAddress, bondKey(v[2].Address())); got.Cmp(ether(90)) != 0 {
		t.Fatalf("v2 bond after 10%% slash = %s", got)
	}
	// The same evidence again is rejected; so is evidence with matching votes.
	dup := sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &ev, nil)
	if b := e.block(v[2], all, dup); len(b.Transactions()) != 1 {
		t.Fatal("duplicate evidence included")
	}
	e.sysN--
	same := types.DoubleSignEvidence{A: vote(common.Hash{1}), B: vote(common.Hash{1})}
	bad := sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &same, nil)
	if b := e.block(v[3], all, bad); len(b.Transactions()) != 1 {
		t.Fatal("non-conflicting evidence included")
	}
	e.sysN--

	// Adding v4 requires the bond.
	add := &types.ValidatorChange{Op: types.ValsetAdd, Validator: record(v4), Epoch: 1}
	approve(t, bc, add, v[0], v[1], v[3])
	low := sysTx(t, bc, e.sys, &e.sysN, types.ValidatorSysAddress, add, ether(50))
	if b := e.block(v[0], all, low); len(b.Transactions()) != 1 {
		t.Fatal("validator add without full bond included")
	}
	e.sysN--
	ok := sysTx(t, bc, e.sys, &e.sysN, types.ValidatorSysAddress, add, ether(100))
	if b := e.block(v[1], all, ok); len(b.Transactions()) != 2 {
		t.Fatal("bonded validator add not included")
	}
	if got := e.num(types.BondAddress, bondKey(v4.Address())); got.Cmp(ether(100)) != 0 {
		t.Fatalf("v4 bond %s", got)
	}
	for bc.CurrentBlock().Number() < 16 {
		e.block(v[3], all)
	}
	if p := e.num(types.RewardsAddress, lastRewardKey(v[2].Address())); p.Sign() != 0 {
		t.Fatal("jailed v2 must get no reward in epoch 1")
	}
	if p := e.num(types.RewardsAddress, lastRewardKey(v[3].Address())); p.Sign() <= 0 {
		t.Fatal("v3 with full participation must be paid in epoch 1")
	}
	if bc.CurrentValidators().Size() != 5 {
		t.Fatal("v4 not active in epoch 2")
	}

	// ---- epoch 2 (17..24): remove v0 (effective epoch 3). v0 double-signs at
	// height 18. Its bond stays locked while evidence about epoch 2 is still
	// accepted (EvidenceMaxAgeEpochs = 2: through epoch 4) and is released at
	// the end of epoch 4 - so evidence submitted in epoch 4 still slashes it.
	five := append(append([]*pq.PrivateKey{}, v...), v4)
	rm := &types.ValidatorChange{Op: types.ValsetRemove, Validator: types.ValidatorRecord{Address: v[0].Address()}, Epoch: 2}
	approve(t, bc, rm, v[1], v[2], v[3], v4)
	e.block(v[1], five, sysTx(t, bc, e.sys, &e.sysN, types.ValidatorSysAddress, rm, nil)) // 17
	v0vote := func(h common.Hash) types.Vote {
		sig, _ := v[0].Sign(types.DomainVote, types.VoteSignBytes(bc.Config().ChainID, types.Prevote, 18, 0, h))
		return types.Vote{Type: types.Prevote, Height: 18, Round: 0, BlockHash: h, Validator: v[0].Address(), Sig: sig}
	}
	for bc.CurrentBlock().Number() < 24 {
		e.block(v[2], five)
	}
	rest := []*pq.PrivateKey{v[1], v[2], v[3], v4}

	// ---- epoch 3 (25..32): add v5 and remove it again before it ever becomes
	// active. It signed nothing, so its bond comes back at the end of epoch 3
	// (before, such a bond was never released).
	v5 := seedKey(t, pq.AlgSLHDSASHAKE128f, 6)
	add5 := &types.ValidatorChange{Op: types.ValsetAdd, Validator: record(v5), Epoch: 3}
	approve(t, bc, add5, v[1], v[2], v[3])
	rm5 := &types.ValidatorChange{Op: types.ValsetRemove, Validator: types.ValidatorRecord{Address: v5.Address()}, Epoch: 3}
	approve(t, bc, rm5, v[1], v[2], v[3])
	e.block(v[1], rest, sysTx(t, bc, e.sys, &e.sysN, types.ValidatorSysAddress, add5, ether(100))) // 25
	e.block(v[2], rest, sysTx(t, bc, e.sys, &e.sysN, types.ValidatorSysAddress, rm5, nil))         // 26
	if got := e.num(types.BondAddress, bondKey(v5.Address())); got.Cmp(ether(100)) != 0 {
		t.Fatalf("v5 bond %s", got)
	}
	for bc.CurrentBlock().Number() < 32 {
		e.block(v[3], rest)
	}
	if got := e.bal(v5.Address()); got.Cmp(ether(100)) != 0 {
		t.Fatalf("v5 (added and removed in one epoch) got %s back, want its 100 PQC bond", got)
	}
	if e.num(types.BondAddress, bondKey(v5.Address())).Sign() != 0 {
		t.Fatal("v5 bond slot not cleared")
	}
	if bc.CurrentValidators().Contains(v5.Address()) {
		t.Fatal("v5 must not be active")
	}

	// ---- epoch 4 (33..40): v0 left at the end of epoch 2, but its bond is
	// still locked, and evidence about height 18 slashes it.
	if e.num(types.BondAddress, bondKey(v[0].Address())).Cmp(ether(100)) != 0 {
		t.Fatal("v0 bond released while evidence about its last epoch is still valid")
	}
	ev0 := types.DoubleSignEvidence{A: v0vote(common.Hash{1}), B: v0vote(common.Hash{2})}
	if b := e.block(v[1], rest, sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &ev0, nil)); len(b.Transactions()) != 2 { // 33
		t.Fatal("evidence against a departed validator not included")
	}
	if got := e.num(types.BondAddress, bondKey(v[0].Address())); got.Cmp(ether(90)) != 0 {
		t.Fatalf("departed v0 bond after slash = %s, want 90", got)
	}
	balBefore := e.bal(v[0].Address())
	for bc.CurrentBlock().Number() < 39 {
		e.block(v[1], rest)
		if e.num(types.BondAddress, bondKey(v[0].Address())).Sign() == 0 {
			t.Fatal("bond released before the evidence window closed")
		}
	}
	e.block(v[1], rest) // 40 = end of epoch 4
	if e.num(types.BondAddress, bondKey(v[0].Address())).Sign() != 0 {
		t.Fatal("bond not released")
	}
	if got := new(big.Int).Sub(e.bal(v[0].Address()), balBefore); got.Cmp(ether(90)) != 0 {
		t.Fatalf("v0 received %s back, want its remaining 90 PQC bond", got)
	}
	// The bond account holds exactly the bonds still owed.
	owed := new(big.Int)
	for _, k := range append(append([]*pq.PrivateKey{}, v...), v4, v5) {
		owed.Add(owed, e.num(types.BondAddress, bondKey(k.Address())))
	}
	if got := e.bal(types.BondAddress); got.Cmp(owed) != 0 {
		t.Fatalf("bond account %s, sum of bond slots %s", got, owed)
	}
}

func sysTx(t *testing.T, bc *BlockChain, payer *pq.PrivateKey, nonce *uint64, to common.Address, payload interface{}, value *big.Int) *types.Transaction {
	data, _ := rlp.EncodeToBytes(payload)
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: bc.Config().ChainID, Nonce: *nonce, GasPrice: gwei,
		Gas: TxIntrinsicGas(data, &to), To: &to, Value: value, Data: data}), payer)
	if err != nil {
		t.Fatal(err)
	}
	*nonce++
	return tx
}

// TestProposalEvidenceAndReporterReward: a validator that signs two
// different proposals for one (height, round) is slashed like a vote
// double-signer, and whoever submits the evidence receives
// EvidenceRewardBps (default 10%) of the slashed amount.
func TestProposalEvidenceAndReporterReward(t *testing.T) {
	v := []*pq.PrivateKey{seedKey(t, pq.AlgSLHDSASHAKE128f, 1), seedKey(t, pq.AlgSLHDSASHAKE128f, 2),
		seedKey(t, pq.AlgSLHDSASHAKE128f, 3), seedKey(t, pq.AlgSLHDSASHAKE128f, 4)}
	payer := seedKey(t, pq.AlgSLHDSASHAKE128f, 9)
	reporter := seedKey(t, pq.AlgSLHDSASHAKE128f, 10)
	g := testGenesis(v[0], payer.Address(), reporter.Address())
	g.EpochLength = 8
	g.Validators = []Validator{genVal(v[0]), genVal(v[1]), genVal(v[2]), genVal(v[3])}
	g.Rewards = &RewardParams{ValidatorBond: (*math.HexOrDecimal256)(ether(100))}
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	e := &incEnv{t: t, bc: bc, v: v, payer: payer, sys: reporter}
	e.block(v[0], v)
	e.block(v[1], v)

	prop := func(blockHash common.Hash) types.SignedProposal {
		p := types.SignedProposal{Height: 2, Round: 0, BlockHash: blockHash, Proposer: v[1].Address()}
		sig, _ := v[1].Sign(types.DomainProposal, p.SignBytes(bc.Config().ChainID))
		p.Sig = sig
		return p
	}
	// Same proposal twice (randomized signatures differ, content does not):
	// not an offense.
	same := types.DoubleProposalEvidence{A: prop(common.Hash{1}), B: prop(common.Hash{1})}
	if b := e.block(v[2], v, sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &same, nil)); len(b.Transactions()) != 1 {
		t.Fatal("non-conflicting proposals accepted as evidence")
	}
	e.sysN--
	// A forged signature is rejected.
	forged := types.DoubleProposalEvidence{A: prop(common.Hash{1}), B: prop(common.Hash{2})}
	forged.B.Sig = append([]byte{}, forged.B.Sig...)
	forged.B.Sig[9] ^= 1
	if b := e.block(v[2], v, sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &forged, nil)); len(b.Transactions()) != 1 {
		t.Fatal("evidence with a forged signature accepted")
	}
	e.sysN--

	ev := types.DoubleProposalEvidence{A: prop(common.Hash{1}), B: prop(common.Hash{2})}
	before := e.bal(reporter.Address())
	burnedBefore := e.num(types.RewardsAddress, burnedKey())
	evTx := sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &ev, nil)
	if b := e.block(v[3], v, evTx); len(b.Transactions()) != 2 {
		t.Fatal("valid double-proposal evidence not included")
	}
	if got := e.num(types.BondAddress, bondKey(v[1].Address())); got.Cmp(ether(90)) != 0 {
		t.Fatalf("bond after slash = %s, want 90", got)
	}
	fee := new(big.Int).Mul(gwei, big.NewInt(int64(evTx.Gas())))
	gain := new(big.Int).Sub(e.bal(reporter.Address()), before)
	if want := new(big.Int).Sub(ether(1), fee); gain.Cmp(want) != 0 { // 10% of the 10 PQC slash
		t.Fatalf("reporter gained %s, want 1 PQC minus the %s fee", gain, fee)
	}
	if burned := new(big.Int).Sub(e.num(types.RewardsAddress, burnedKey()), burnedBefore); burned.Cmp(ether(9)) < 0 {
		t.Fatalf("burned %s, want at least the remaining 9 PQC of the slash", burned)
	}
	if j := e.num(types.RewardsAddress, jailKey(v[1].Address())); j.Sign() == 0 {
		t.Fatal("double proposer not jailed")
	}
	// The same offense is punished once.
	if b := e.block(v[0], v, sysTx(t, bc, e.sys, &e.sysN, types.EvidenceAddress, &ev, nil)); len(b.Transactions()) != 1 {
		t.Fatal("duplicate proposal evidence included")
	}
}

// TestLateSignersCreditOmittedValidator: a validator whose precommit is
// missing from a block's ParentSigners (left out by the proposer, or late)
// is credited by a later block's LateSigners, proven by its signature.
func TestLateSignersCreditOmittedValidator(t *testing.T) {
	v := []*pq.PrivateKey{seedKey(t, pq.AlgSLHDSASHAKE128f, 1), seedKey(t, pq.AlgSLHDSASHAKE128f, 2),
		seedKey(t, pq.AlgSLHDSASHAKE128f, 3), seedKey(t, pq.AlgSLHDSASHAKE128f, 4)}
	payer := seedKey(t, pq.AlgSLHDSASHAKE128f, 9)
	g := testGenesis(v[0], payer.Address())
	g.EpochLength = 64
	g.Validators = []Validator{genVal(v[0]), genVal(v[1]), genVal(v[2]), genVal(v[3])}
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	e := &incEnv{t: t, bc: bc, v: v, payer: payer, sys: payer}
	e.block(v[0], v)           // 1
	b2 := e.block(v[1], v[:3]) // 2: certificate without v3
	e.block(v[2], v)           // 3: ParentSigners(2) lacks v3
	part := func() int64 { return e.num(types.RewardsAddress, partKey(0, v[3].Address())).Int64() }
	before := part()

	// v3's precommit for block 2 arrives late and is added to the stored certificate.
	sig, _ := v[3].Sign(types.DomainVote, types.VoteSignBytes(bc.Config().ChainID, types.Precommit, 2, 0, b2.Hash()))
	late := &types.Vote{Type: types.Precommit, Height: 2, Round: 0, BlockHash: b2.Hash(), Validator: v[3].Address(), Sig: sig}
	if err := bc.AddLateCommitSig(late); err != nil {
		t.Fatal(err)
	}

	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, v[3]) // 4
	if err != nil {
		t.Fatal(err)
	}
	ls := res.Block.Header().LateSigners
	if len(ls) != 1 || ls[0].Height != 2 || !types.BitSet(ls[0].Signers, 3) || types.PopCount(ls[0].Signers) != 1 {
		t.Fatalf("late signers %+v, want v3 for block 2", ls)
	}
	// The proposal travels over the network with its proofs and validates.
	enc, _ := rlp.EncodeToBytes(res.Block)
	wire := new(types.Block)
	if err := rlp.DecodeBytes(enc, wire); err != nil {
		t.Fatal(err)
	}
	if err := bc.ValidateProposal(wire); err != nil {
		t.Fatalf("proposal with late signers rejected: %v", err)
	}
	// A forged late signature is rejected.
	bad := wire.LateCommits()[0]
	forged := &types.CommitCert{Height: bad.Height, Round: bad.Round, BlockHash: bad.BlockHash,
		Sigs: []types.CommitSig{{Index: bad.Sigs[0].Index, Sig: append([]byte{0}, bad.Sigs[0].Sig[1:]...)}}}
	if err := bc.ValidateProposal(wire.WithLateCommits([]*types.CommitCert{forged})); err == nil {
		t.Fatal("forged late signature accepted")
	}
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, v...)); err != nil {
		t.Fatal(err)
	}
	// +1 for block 3 (in ParentSigners of 4) and +1 late for block 2.
	if got := part() - before; got != 2 {
		t.Fatalf("v3 credited %d, want 2", got)
	}
	// Nothing is credited twice: the next block has no late signers.
	if res, _ := bc.BuildBlock(bc.CurrentBlock().Time()+1, nil, v[0]); len(res.Block.Header().LateSigners) != 0 {
		t.Fatal("already credited signature offered again")
	}
}
