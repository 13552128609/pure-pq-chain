package core

import (
	"encoding/hex"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

var gwei = big.NewInt(1e9)

func seedKey(t testing.TB, alg pq.Alg, b byte) *pq.PrivateKey {
	seed := make([]byte, 32)
	seed[0] = b
	k, err := pq.KeyFromSeed(alg, seed)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func genVal(k *pq.PrivateKey) Validator {
	pub := k.Public()
	return Validator{Address: k.Address(), Alg: pub.Alg.String(), PubKey: hex.EncodeToString(pub.Bytes), NodeID: common.Address{0xee, k.Address()[0], k.Address()[1]}}
}

func testGenesis(val *pq.PrivateKey, funded ...common.Address) *Genesis {
	g := &Genesis{
		ChainID: 7777, Timestamp: 1_700_000_000, GasLimit: 30_000_000, BlockPeriod: 1,
		MinGasPrice: (*math.HexOrDecimal256)(gwei),
		Validators:  []Validator{genVal(val)},
		Alloc:       map[common.Address]GenesisAccount{},
	}
	for _, a := range funded {
		g.Alloc[a] = GenesisAccount{Balance: (*math.HexOrDecimal256)(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))}
	}
	return g
}

// certify signs round-0 precommits for b with the given validator keys.
func certify(t testing.TB, bc *BlockChain, b *types.Block, keys ...*pq.PrivateKey) *types.CommitCert {
	vs, err := bc.ValidatorSetAt(b.Number())
	if err != nil {
		t.Fatal(err)
	}
	c := &types.CommitCert{Height: b.Number(), BlockHash: b.Hash()}
	msg := types.VoteSignBytes(bc.Config().ChainID, types.Precommit, b.Number(), 0, b.Hash())
	for _, k := range keys {
		sig, err := k.Sign(types.DomainVote, msg)
		if err != nil {
			t.Fatal(err)
		}
		c.Sigs = append(c.Sigs, types.CommitSig{Index: uint32(vs.Index(k.Address())), Sig: sig})
	}
	return c
}

// produce builds, certifies and inserts one block.
func produce(t testing.TB, bc *BlockChain, proposer *pq.PrivateKey, txs []*types.Transaction, signers ...*pq.PrivateKey) *types.Block {
	res, err := bc.BuildBlock(bc.CurrentBlock().Time()+1, txs, proposer)
	if err != nil {
		t.Fatal(err)
	}
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, signers...)); err != nil {
		t.Fatal(err)
	}
	return res.Block
}

func transfer(t testing.TB, k *pq.PrivateKey, nonce uint64, to common.Address, value *big.Int) *types.Transaction {
	tx, err := types.SignTx(types.NewTx(types.TxData{
		ChainID: big.NewInt(7777), Nonce: nonce, GasPrice: gwei, Gas: IntrinsicGas(nil), To: &to, Value: value,
	}), k)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestTransfersEndToEnd(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	bob := seedKey(t, pq.AlgSLHDSASHAKE128f, 3).Address()
	carol := seedKey(t, pq.AlgSLHDSASHAKE128s, 4) // default user param set

	dir := t.TempDir()
	db, err := OpenDatabase(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	g := testGenesis(val, alice.Address(), carol.Address())
	bc, err := NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}

	one := big.NewInt(1e18)
	txs := []*types.Transaction{
		transfer(t, alice, 0, bob, one),
		transfer(t, alice, 1, bob, one),
		transfer(t, carol, 0, bob, one),
		transfer(t, alice, 1, bob, one), // duplicate nonce: must be dropped
	}
	parent := bc.CurrentBlock()
	res, err := bc.BuildBlock(parent.Time()+1, txs, val)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.Block.Transactions()); n != 3 {
		t.Fatalf("included %d txs, want 3", n)
	}
	if len(res.Dropped) != 1 {
		t.Fatalf("dropped %d, want 1", len(res.Dropped))
	}
	if err := bc.InsertBlock(res.Block, certify(t, bc, res.Block, val)); err != nil {
		t.Fatal(err)
	}

	st, _ := bc.State()
	if got := st.GetBalance(bob).ToBig(); got.Cmp(big.NewInt(3e18)) != 0 {
		t.Fatalf("bob balance %s", got)
	}
	fee := new(big.Int).Mul(gwei, big.NewInt(int64(IntrinsicGas(nil))))
	wantAlice := new(big.Int).Sub(new(big.Int).Mul(big.NewInt(1000), one), new(big.Int).Mul(big.NewInt(2), new(big.Int).Add(one, fee)))
	if got := st.GetBalance(alice.Address()).ToBig(); got.Cmp(wantAlice) != 0 {
		t.Fatalf("alice balance %s want %s", got, wantAlice)
	}
	// M6: the proposer takes 10% of the block's fees (no bonus for block 1,
	// whose parent is genesis); the other 90% waits in the fee pool for the
	// epoch settlement.
	allFees := new(big.Int).Mul(fee, big.NewInt(3))
	if got := st.GetBalance(val.Address()).ToBig(); got.Cmp(new(big.Int).Div(allFees, big.NewInt(10))) != 0 {
		t.Fatalf("proposer fee %s", got)
	}
	if got := st.GetBalance(types.FeePoolAddress).ToBig(); got.Cmp(new(big.Int).Sub(allFees, new(big.Int).Div(allFees, big.NewInt(10)))) != 0 {
		t.Fatalf("fee pool %s", got)
	}
	if st.GetNonce(alice.Address()) != 2 {
		t.Fatal("alice nonce")
	}
	r := bc.GetReceipt(txs[2].Hash())
	if r == nil || r.Status != types.ReceiptStatusSuccessful || r.BlockNumber != 1 || r.From != carol.Address() {
		t.Fatalf("bad receipt %+v", r)
	}

	// Restart from disk: head and state must survive.
	head := bc.CurrentBlock().Hash()
	bc.Close()
	db, err = OpenDatabase(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	bc, err = NewBlockChain(db, g)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if bc.CurrentBlock().Hash() != head {
		t.Fatal("head lost after restart")
	}
	st, _ = bc.State()
	if st.GetBalance(bob).ToBig().Cmp(big.NewInt(3e18)) != 0 {
		t.Fatal("state lost after restart")
	}
}

func TestRejectInvalidBlocks(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	other := seedKey(t, pq.AlgSLHDSASHAKE128f, 9)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, testGenesis(val, alice.Address()))
	if err != nil {
		t.Fatal(err)
	}
	parent := bc.CurrentBlock()
	res, err := bc.BuildBlock(parent.Time()+1, []*types.Transaction{transfer(t, alice, 0, other.Address(), big.NewInt(5))}, val)
	if err != nil {
		t.Fatal(err)
	}
	good := res.Block

	cert := certify(t, bc, good, val)
	// Non-validator cannot build.
	if _, err := bc.BuildBlock(parent.Time()+1, nil, other); err == nil {
		t.Fatal("non-validator built a block")
	}
	// No certificate / certificate signed by a non-validator / for another block.
	if err := bc.InsertBlock(good, nil); err == nil {
		t.Fatal("accepted block without certificate")
	}
	if err := bc.InsertBlock(good, certify(t, bc, good)); err == nil {
		t.Fatal("accepted empty certificate")
	}
	badCert := *cert
	badCert.Sigs = []types.CommitSig{{Index: 0, Sig: cert.Sigs[0].Sig[:len(cert.Sigs[0].Sig)-1]}}
	if err := bc.InsertBlock(good, &badCert); err == nil {
		t.Fatal("accepted truncated certificate signature")
	}
	// Seal by a different key over the same header.
	forged, _ := types.SealBlock(good, other)
	if err := bc.InsertBlock(forged, cert); err == nil {
		t.Fatal("accepted block sealed by wrong key")
	}
	// Tampered state root (re-sealed by the real validator still fails execution check).
	h := good.Header()
	h.StateRoot = common.Hash{1}
	bad, _ := types.SealBlock(types.NewBlock(h, good.Transactions()), val)
	if err := bc.InsertBlock(bad, certify(t, bc, bad, val)); err == nil {
		t.Fatal("accepted wrong state root")
	}
	// Too early timestamp.
	h = good.Header()
	h.Time = parent.Time()
	early, _ := types.SealBlock(types.NewBlock(h, good.Transactions()), val)
	if err := bc.InsertBlock(early, certify(t, bc, early, val)); err == nil {
		t.Fatal("accepted early block")
	}
	// Signature bytes corrupted after RLP round trip.
	enc, _ := rlp.EncodeToBytes(good)
	var dec types.Block
	if err := rlp.DecodeBytes(enc, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Hash() != good.Hash() {
		t.Fatal("rlp round trip changed hash")
	}
	s := dec.Seal()
	s.Sig[10] ^= 0xff
	if err := bc.InsertBlock(dec.WithSeal(s), cert); err == nil {
		t.Fatal("accepted corrupted seal")
	}
	// The genuine block is accepted.
	if err := bc.InsertBlock(good, cert); err != nil {
		t.Fatal(err)
	}
}

func TestTxRejections(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	mallory := seedKey(t, pq.AlgSLHDSASHAKE128f, 5)
	db, _ := OpenDatabase("")
	bc, _ := NewBlockChain(db, testGenesis(val, alice.Address()))
	cfg := bc.Config()
	to := mallory.Address()

	// Mallory re-signs Alice's tx fields with her own key: sender becomes Mallory (unfunded).
	tx := transfer(t, alice, 0, to, big.NewInt(1))
	if from, err := tx.Verify(cfg.ChainID); err != nil || from != alice.Address() {
		t.Fatal("valid tx rejected")
	}
	// Swap in Mallory's pubkey but keep Alice's signature -> invalid.
	var d types.TxData
	raw, _ := tx.MarshalBinary()
	rlp.DecodeBytes(raw, &d)
	d.PubKey = mallory.Public().Bytes
	if _, err := types.NewTx(d).Verify(cfg.ChainID); err == nil {
		t.Fatal("pubkey swap accepted")
	}
	// Wrong chain id.
	if _, err := tx.Verify(big.NewInt(1)); err == nil {
		t.Fatal("wrong chain id accepted")
	}
	// Contract creation (M4) needs 53000 + calldata + SLH-DSA surcharge.
	low := types.NewTx(types.TxData{ChainID: cfg.ChainID, GasPrice: gwei, Gas: 50000, Data: []byte{1}})
	low, _ = types.SignTx(low, alice)
	if err := ValidateTxStateless(cfg, low); err == nil {
		t.Fatal("creation below intrinsic gas accepted")
	}
	cr, _ := types.SignTx(types.NewTx(types.TxData{ChainID: cfg.ChainID, GasPrice: gwei, Gas: 100000, Data: []byte{1}}), alice)
	if err := ValidateTxStateless(cfg, cr); err != nil {
		t.Fatalf("valid creation rejected: %v", err)
	}
	// Gas price under minimum.
	cheap, _ := types.SignTx(types.NewTx(types.TxData{ChainID: cfg.ChainID, GasPrice: big.NewInt(1), Gas: IntrinsicGas(nil), To: &to}), alice)
	if err := ValidateTxStateless(cfg, cheap); err == nil {
		t.Fatal("underpriced accepted")
	}
}
