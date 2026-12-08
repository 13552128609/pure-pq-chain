//go:build js && wasm

// Command pqwasm compiles PQ-Chain's signing core (SLH-DSA via CIRCL, address
// derivation, keystore and transaction encoding) to WebAssembly, so the JS
// SDK uses byte-for-byte the same code as the node.
//
//	GOOS=js GOARCH=wasm go build -o sdk/js/pqchain.wasm ./cmd/pqwasm
//
// Every exported function takes and returns JSON-friendly JS values; errors
// are returned as {error: "..."}.
package main

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"syscall/js"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func main() {
	api := map[string]interface{}{
		"generateKey":       wrap(generateKey),
		"keyFromSeed":       wrap(keyFromSeed),
		"decryptKeystore":   wrap(decryptKeystore),
		"encryptKeystore":   wrap(encryptKeystore),
		"signTransaction":   wrap(signTransaction),
		"decodeTransaction": wrap(decodeTransaction),
		"sign":              wrap(sign),
		"verify":            wrap(verify),
		"addressOf":         wrap(addressOf),
	}
	js.Global().Set("pqchain", js.ValueOf(api))
	if cb := js.Global().Get("__pqchainReady"); cb.Type() == js.TypeFunction {
		cb.Invoke()
	}
	select {} // keep the Go runtime alive
}

func wrap(f func(args []js.Value) (interface{}, error)) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) (out interface{}) {
		defer func() {
			if r := recover(); r != nil {
				out = js.ValueOf(map[string]interface{}{"error": "panic: " + toString(r)})
			}
		}()
		v, err := f(args)
		if err != nil {
			return js.ValueOf(map[string]interface{}{"error": err.Error()})
		}
		return js.ValueOf(v)
	})
}

func toString(v interface{}) string {
	if e, ok := v.(error); ok {
		return e.Error()
	}
	if s, ok := v.(string); ok {
		return s
	}
	return "unknown"
}

func arg(args []js.Value, i int) string {
	if i >= len(args) || args[i].IsUndefined() || args[i].IsNull() {
		return ""
	}
	return args[i].String()
}

func algArg(s string) (pq.Alg, error) {
	if s == "" {
		return pq.Default, nil
	}
	return pq.AlgByName(s)
}

func keyInfo(k *pq.PrivateKey) map[string]interface{} {
	pub := k.Public()
	return map[string]interface{}{
		"alg":        k.Alg().String(),
		"address":    k.Address().Hex(),
		"publicKey":  "0x" + hex.EncodeToString(pub.Bytes),
		"privateKey": "0x" + hex.EncodeToString(k.Bytes()),
	}
}

func loadKey(algName, privHex string) (*pq.PrivateKey, error) {
	alg, err := algArg(algName)
	if err != nil {
		return nil, err
	}
	return pq.PrivateKeyFromBytes(alg, common.FromHex(privHex))
}

// generateKey(alg?) -> {alg, address, publicKey, privateKey}
func generateKey(args []js.Value) (interface{}, error) {
	alg, err := algArg(arg(args, 0))
	if err != nil {
		return nil, err
	}
	k, err := pq.GenerateKey(alg)
	if err != nil {
		return nil, err
	}
	return keyInfo(k), nil
}

// keyFromSeed(alg, seedHex>=32 bytes) -> key info (deterministic)
func keyFromSeed(args []js.Value) (interface{}, error) {
	alg, err := algArg(arg(args, 0))
	if err != nil {
		return nil, err
	}
	k, err := pq.KeyFromSeed(alg, common.FromHex(arg(args, 1)))
	if err != nil {
		return nil, err
	}
	return keyInfo(k), nil
}

// decryptKeystore(json, password) -> key info (same files as pqwallet)
func decryptKeystore(args []js.Value) (interface{}, error) {
	k, err := pq.DecryptKey([]byte(arg(args, 0)), arg(args, 1))
	if err != nil {
		return nil, err
	}
	return keyInfo(k), nil
}

// encryptKeystore(alg, privHex, password) -> json string
func encryptKeystore(args []js.Value) (interface{}, error) {
	k, err := loadKey(arg(args, 0), arg(args, 1))
	if err != nil {
		return nil, err
	}
	data, err := pq.EncryptKey(k, arg(args, 2), pq.StandardKDF)
	return string(data), err
}

func bigArg(v js.Value, name string) (*big.Int, error) {
	if v.IsUndefined() || v.IsNull() {
		return new(big.Int), nil
	}
	s := v.String()
	if v.Type() == js.TypeNumber {
		s = big.NewFloat(v.Float()).Text('f', 0)
	}
	b, ok := new(big.Int).SetString(strings.TrimSpace(s), 0)
	if !ok || b.Sign() < 0 {
		return nil, errors.New("bad " + name)
	}
	return b, nil
}

// signTransaction(alg, privHex, tx) where tx = {chainId, nonce, gasPrice,
// gas, to (null = create), value, data} as decimal/hex strings or numbers.
// -> {raw, hash, from, size}
func signTransaction(args []js.Value) (interface{}, error) {
	k, err := loadKey(arg(args, 0), arg(args, 1))
	if err != nil {
		return nil, err
	}
	if len(args) < 3 || args[2].Type() != js.TypeObject {
		return nil, errors.New("tx object required")
	}
	t := args[2]
	var d types.TxData
	if d.ChainID, err = bigArg(t.Get("chainId"), "chainId"); err != nil {
		return nil, err
	}
	nonce, err := bigArg(t.Get("nonce"), "nonce")
	if err != nil {
		return nil, err
	}
	gas, err := bigArg(t.Get("gas"), "gas")
	if err != nil {
		return nil, err
	}
	d.Nonce, d.Gas = nonce.Uint64(), gas.Uint64()
	if d.GasPrice, err = bigArg(t.Get("gasPrice"), "gasPrice"); err != nil {
		return nil, err
	}
	if d.Value, err = bigArg(t.Get("value"), "value"); err != nil {
		return nil, err
	}
	if to := t.Get("to"); !to.IsUndefined() && !to.IsNull() && to.String() != "" {
		if !common.IsHexAddress(to.String()) {
			return nil, errors.New("bad to address")
		}
		a := common.HexToAddress(to.String())
		d.To = &a
	}
	if data := t.Get("data"); !data.IsUndefined() && !data.IsNull() {
		d.Data = common.FromHex(data.String())
	}
	tx, err := types.SignTx(types.NewTx(d), k)
	if err != nil {
		return nil, err
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"raw":  "0x" + hex.EncodeToString(raw),
		"hash": tx.Hash().Hex(),
		"from": tx.From().Hex(),
		"size": int(tx.Size()),
	}, nil
}

// decodeTransaction(rawHex) -> fields + signature verification result
func decodeTransaction(args []js.Value) (interface{}, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(common.FromHex(arg(args, 0))); err != nil {
		return nil, err
	}
	_, verr := tx.Verify(tx.ChainID())
	out := map[string]interface{}{
		"hash": tx.Hash().Hex(), "from": tx.From().Hex(), "nonce": int(tx.Nonce()),
		"chainId": tx.ChainID().String(), "gasPrice": tx.GasPrice().String(), "gas": int(tx.Gas()),
		"value": tx.Value().String(), "data": "0x" + hex.EncodeToString(tx.Data()),
		"alg": tx.Alg().String(), "validSignature": verr == nil,
	}
	if to := tx.To(); to != nil {
		out["to"] = to.Hex()
	} else {
		out["to"] = nil
	}
	return out, nil
}

// sign(alg, privHex, domain, msgHex) -> sigHex. Use domain "PQCHAIN/EVM/v1/<chainId>"
// for signatures verified by contracts through the 0x..0901 precompile.
func sign(args []js.Value) (interface{}, error) {
	k, err := loadKey(arg(args, 0), arg(args, 1))
	if err != nil {
		return nil, err
	}
	sig, err := k.Sign(arg(args, 2), common.FromHex(arg(args, 3)))
	if err != nil {
		return nil, err
	}
	return "0x" + hex.EncodeToString(sig), nil
}

// verify(alg, pubHex, domain, msgHex, sigHex) -> bool
func verify(args []js.Value) (interface{}, error) {
	alg, err := algArg(arg(args, 0))
	if err != nil {
		return nil, err
	}
	pub := pq.PublicKey{Alg: alg, Bytes: common.FromHex(arg(args, 1))}
	return pq.Verify(pub, arg(args, 2), common.FromHex(arg(args, 3)), common.FromHex(arg(args, 4))), nil
}

// addressOf(alg, pubHex) -> address
func addressOf(args []js.Value) (interface{}, error) {
	alg, err := algArg(arg(args, 0))
	if err != nil {
		return nil, err
	}
	return pq.AddressOf(alg, common.FromHex(arg(args, 1))).Hex(), nil
}
