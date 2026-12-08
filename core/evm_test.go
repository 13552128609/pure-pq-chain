package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/wanchain/pure-pq-chain/contracts"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

type evmEnv struct {
	t     *testing.T
	bc    *BlockChain
	val   *pq.PrivateKey
	nonce map[common.Address]uint64
}

func newEVMEnv(t *testing.T, funded ...*pq.PrivateKey) *evmEnv {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	var addrs []common.Address
	for _, k := range funded {
		addrs = append(addrs, k.Address())
	}
	db, _ := OpenDatabase("")
	bc, err := NewBlockChain(db, testGenesis(val, addrs...))
	if err != nil {
		t.Fatal(err)
	}
	return &evmEnv{t: t, bc: bc, val: val, nonce: map[common.Address]uint64{}}
}

// send signs, mines and returns the receipt of a tx (to == nil: deploy).
func (e *evmEnv) send(k *pq.PrivateKey, to *common.Address, data []byte, gas uint64) *types.Receipt {
	e.t.Helper()
	if gas == 0 {
		g, err := e.bc.EstimateGas(CallMsg{From: k.Address(), To: to, Data: data})
		if err != nil {
			e.t.Fatalf("estimate: %v", err)
		}
		gas = g
	}
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: e.bc.Config().ChainID, Nonce: e.nonce[k.Address()],
		GasPrice: gwei, Gas: gas, To: to, Data: data}), k)
	if err != nil {
		e.t.Fatal(err)
	}
	b := produce(e.t, e.bc, e.val, []*types.Transaction{tx}, e.val)
	if len(b.Transactions()) != 1 {
		e.t.Fatal("tx not included")
	}
	e.nonce[k.Address()]++
	return e.bc.GetReceipt(tx.Hash())
}

func (e *evmEnv) call(to common.Address, a *contracts.Artifact, method string, args ...interface{}) []interface{} {
	e.t.Helper()
	data, err := a.ABI.Pack(method, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := e.bc.Call(CallMsg{To: &to, Data: data}, nil)
	if err != nil || res.Err != nil {
		e.t.Fatalf("call %s: %v %v", method, err, res)
	}
	out, err := a.ABI.Unpack(method, res.Return)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func TestERC20AndFactory(t *testing.T) {
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	bob := seedKey(t, pq.AlgSLHDSASHAKE128f, 3).Address()
	e := newEVMEnv(t, alice)
	tok := contracts.MustLoad("PQToken")

	supply := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e18))
	code, _ := tok.DeployData("Quantum Safe Dollar", "QSD", supply, alice.Address())
	r := e.send(alice, nil, code, 0)
	if r.Status != types.ReceiptStatusSuccessful || r.ContractAddress != crypto.CreateAddress(alice.Address(), 0) {
		t.Fatalf("deploy failed: %+v", r)
	}
	addr := r.ContractAddress
	if c, _ := e.bc.GetCode(addr, e.bc.CurrentBlock()); len(c) == 0 {
		t.Fatal("no code at token address")
	}
	if len(r.Logs) != 1 || r.Logs[0].Topics[0] != tok.ABI.Events["Transfer"].ID {
		t.Fatal("mint Transfer event missing")
	}
	t.Logf("ERC-20 deploy gas: %d", r.GasUsed)

	if got := e.call(addr, tok, "symbol")[0].(string); got != "QSD" {
		t.Fatalf("symbol %q", got)
	}
	if got := e.call(addr, tok, "balanceOf", alice.Address())[0].(*big.Int); got.Cmp(supply) != 0 {
		t.Fatalf("alice balance %s", got)
	}

	// Token transfer.
	amount := big.NewInt(12345)
	data, _ := tok.ABI.Pack("transfer", bob, amount)
	r = e.send(alice, &addr, data, 0)
	if r.Status != types.ReceiptStatusSuccessful || len(r.Logs) != 1 || r.Logs[0].BlockNumber != e.bc.CurrentBlock().Number() {
		t.Fatalf("transfer: %+v", r)
	}
	t.Logf("ERC-20 transfer gas: %d", r.GasUsed)
	if got := e.call(addr, tok, "balanceOf", bob)[0].(*big.Int); got.Cmp(amount) != 0 {
		t.Fatalf("bob balance %s", got)
	}
	logs, _ := e.bc.GetLogs(FilterQuery{From: 0, To: e.bc.CurrentBlock().Number(), Addresses: []common.Address{addr},
		Topics: [][]common.Hash{{tok.ABI.Events["Transfer"].ID}}})
	if len(logs) != 2 {
		t.Fatalf("getLogs found %d Transfer events, want 2", len(logs))
	}

	// Over-spend reverts: included with status 0, gas paid, nonce used.
	data, _ = tok.ABI.Pack("transfer", bob, new(big.Int).Mul(supply, big.NewInt(2)))
	if _, err := e.bc.EstimateGas(CallMsg{From: alice.Address(), To: &addr, Data: data}); err == nil {
		t.Fatal("estimateGas should report the revert")
	}
	before, _ := e.bc.State()
	balBefore := before.GetBalance(alice.Address()).ToBig()
	r = e.send(alice, &addr, data, 100_000)
	if r.Status != types.ReceiptStatusFailed {
		t.Fatal("over-spend did not revert")
	}
	after, _ := e.bc.State()
	if after.GetBalance(alice.Address()).ToBig().Cmp(balBefore) >= 0 || after.GetNonce(alice.Address()) != 3 {
		t.Fatal("reverted tx must still pay gas and use its nonce")
	}

	// Factory: issue a token without writing Solidity.
	fac := contracts.MustLoad("TokenFactory")
	r = e.send(alice, nil, fac.Bin, 0)
	facAddr := r.ContractAddress
	data, _ = fac.ABI.Pack("createToken", "Gold", "GLD", big.NewInt(777))
	r = e.send(alice, &facAddr, data, 0)
	if r.Status != types.ReceiptStatusSuccessful {
		t.Fatal("createToken failed")
	}
	ev := fac.ABI.Events["TokenCreated"]
	var newTok common.Address
	for _, l := range r.Logs {
		if l.Topics[0] == ev.ID {
			newTok = common.BytesToAddress(l.Topics[1].Bytes())
		}
	}
	if got := e.call(newTok, tok, "balanceOf", alice.Address())[0].(*big.Int); got.Int64() != 777 {
		t.Fatalf("factory token balance %s", got)
	}
}

// TestPrecompileSet pins the exact precompile set: no precompile whose
// security rests on discrete logs or pairings may be reachable.
func TestPrecompileSet(t *testing.T) {
	want := map[common.Address]bool{SLHDSAVerifyAddress: true}
	for _, b := range []byte{0x02, 0x03, 0x04, 0x05, 0x09} {
		want[common.BytesToAddress([]byte{b})] = true
	}
	got := Precompiles(big.NewInt(7777))
	if len(got) != len(want) {
		t.Fatalf("%d precompiles, want %d", len(got), len(want))
	}
	for a := range got {
		if !want[a] {
			t.Fatalf("unexpected precompile %s", a)
		}
	}

	e := newEVMEnv(t)
	call := func(addr byte, input []byte) []byte {
		to := common.BytesToAddress([]byte{addr})
		res, err := e.bc.Call(CallMsg{To: &to, Data: input}, nil)
		if err != nil || res.Err != nil {
			t.Fatalf("call 0x%02x: %v %v", addr, err, res)
		}
		return res.Return
	}
	// Removed: inputs that the real precompiles accept now return nothing.
	for _, c := range []struct {
		addr  byte
		input []byte
	}{
		{0x01, make([]byte, 128)}, // ecrecover
		{0x06, make([]byte, 128)}, // bn256Add(O, O) = O
		{0x07, make([]byte, 96)},  // bn256ScalarMul(O, 0) = O
		{0x08, nil},               // empty pairing = true
		{0x0a, make([]byte, 192)}, // KZG point evaluation
	} {
		if out := call(c.addr, c.input); len(out) != 0 {
			t.Fatalf("precompile 0x%02x still active: returned %x", c.addr, out)
		}
	}
	// Kept: sha256 still works.
	if out := call(0x02, []byte("abc")); len(out) != 32 {
		t.Fatalf("sha256 returned %d bytes", len(out))
	}
}

func TestSLHDSAPrecompileAndNoEcrecover(t *testing.T) {
	alice := seedKey(t, pq.AlgSLHDSASHAKE128f, 2)
	e := newEVMEnv(t, alice)
	demo := contracts.MustLoad("PQVerifyDemo")
	r := e.send(alice, nil, demo.Bin, 0)
	addr := r.ContractAddress

	msg := crypto.Keccak256Hash([]byte("pay 100 to bob"))
	for _, alg := range []pq.Alg{pq.AlgSLHDSASHAKE128s, pq.AlgSLHDSASHAKE128f} {
		signer, _ := pq.KeyFromSeed(alg, make([]byte, 32))
		pub := signer.Public()
		sig, _ := signer.Sign(EVMDomain(e.bc.Config().ChainID), msg.Bytes())
		if !e.call(addr, demo, "check", uint8(alg), msg, pub.Bytes, sig)[0].(bool) {
			t.Fatalf("%s: valid signature rejected", alg)
		}
		bad := append([]byte{}, sig...)
		bad[50] ^= 1
		if e.call(addr, demo, "check", uint8(alg), msg, pub.Bytes, bad)[0].(bool) {
			t.Fatalf("%s: tampered signature accepted", alg)
		}
		// A signature for another network (or the bare, chain-less domain)
		// must not verify here.
		for _, d := range []string{EVMDomain(big.NewInt(9999)), DomainEVM} {
			other, _ := signer.Sign(d, msg.Bytes())
			if e.call(addr, demo, "check", uint8(alg), msg, pub.Bytes, other)[0].(bool) {
				t.Fatalf("%s: signature under %q accepted on chain %s", alg, d, e.bc.Config().ChainID)
			}
		}
		// A transaction-domain signature must not verify in the EVM domain.
		txSig, _ := signer.Sign(pq.DomainTx, msg.Bytes())
		if e.call(addr, demo, "check", uint8(alg), msg, pub.Bytes, txSig)[0].(bool) {
			t.Fatalf("%s: cross-domain signature accepted", alg)
		}
		data, _ := demo.ABI.Pack("checkAndLog", uint8(alg), msg, pub.Bytes, sig)
		r := e.send(alice, &addr, data, 0)
		t.Logf("%s on-chain verify tx: %d gas, %d bytes calldata", alg, r.GasUsed, len(data))
	}
	// ecrecover is disabled: always address(0), even for a valid secp256k1 signature.
	sk, _ := crypto.GenerateKey()
	h := crypto.Keccak256Hash([]byte("x"))
	sig, _ := crypto.Sign(h.Bytes(), sk)
	var rr, ss [32]byte
	copy(rr[:], sig[:32])
	copy(ss[:], sig[32:64])
	got := e.call(addr, demo, "ecrecoverProbe", h, sig[64]+27, rr, ss)[0].(common.Address)
	if got != (common.Address{}) {
		t.Fatalf("ecrecover returned %s, want zero address", got)
	}
}
