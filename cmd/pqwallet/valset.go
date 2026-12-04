package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// Validator change workflow (all signatures are SLH-DSA):
//
//	valset-propose  -> change.json            (anyone; reads current epoch from a node)
//	valset-sign     -> adds one approval      (each current validator, with its consensus key)
//	valset-submit   -> system transaction     (any funded account, once >= quorum approvals)
type changeFile struct {
	ChainID uint64        `json:"chainId"`
	Op      string        `json:"op"`
	Change  hexutil.Bytes `json:"change"` // RLP of types.ValidatorChange
}

func loadChange(path string) (*changeFile, *types.ValidatorChange, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var f changeFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, nil, err
	}
	ch := new(types.ValidatorChange)
	if err := rlp.DecodeBytes(f.Change, ch); err != nil {
		return nil, nil, err
	}
	return &f, ch, nil
}

func saveChange(path string, f *changeFile, ch *types.ValidatorChange) error {
	enc, err := rlp.EncodeToBytes(ch)
	if err != nil {
		return err
	}
	f.Change = enc
	data, _ := json.MarshalIndent(f, "", "  ")
	return os.WriteFile(path, data, 0o644)
}

func cmdValsetPropose(args []string) error {
	fs := flag.NewFlagSet("valset-propose", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	op := fs.String("op", "add", "add | remove")
	keyFile := fs.String("key", "", "add: keystore of the NEW validator's consensus key (only its public part is read)")
	nodeID := fs.String("node-id", "", "add: P2P node ID of the new validator")
	addr := fs.String("address", "", "remove: validator address")
	out := fs.String("out", "change.json", "output file")
	fs.Parse(args)

	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return err
	}
	var vinfo struct {
		Epoch uint64 `json:"epoch"`
	}
	if err := c.Call(ctx, &vinfo, "pq_getValidators"); err != nil {
		return err
	}
	ch := &types.ValidatorChange{Epoch: vinfo.Epoch}
	switch *op {
	case "add":
		data, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		pub, err := pq.KeyFilePublic(data)
		if err != nil {
			return err
		}
		if !common.IsHexAddress(*nodeID) {
			return fmt.Errorf("--node-id required")
		}
		ch.Op = types.ValsetAdd
		ch.Validator = types.ValidatorRecord{Address: pub.Address(), Alg: uint8(pub.Alg), PubKey: pub.Bytes, NodeID: common.HexToAddress(*nodeID)}
		if err := ch.Validator.Validate(); err != nil {
			return err
		}
	case "remove":
		if !common.IsHexAddress(*addr) {
			return fmt.Errorf("--address required")
		}
		ch.Op = types.ValsetRemove
		ch.Validator = types.ValidatorRecord{Address: common.HexToAddress(*addr)}
	default:
		return fmt.Errorf("--op must be add or remove")
	}
	if err := saveChange(*out, &changeFile{ChainID: chainID.Uint64(), Op: *op}, ch); err != nil {
		return err
	}
	fmt.Printf("proposed %s of %s for epoch %d -> %s\nnext: each current validator runs `pqwallet valset-sign --change %s --key <validator keystore>`\n",
		*op, ch.Validator.Address, ch.Epoch, *out, *out)
	return nil
}

func cmdValsetSign(args []string) error {
	fs := flag.NewFlagSet("valset-sign", flag.ExitOnError)
	path := fs.String("change", "change.json", "change file")
	keyFile := fs.String("key", "", "this validator's consensus keystore")
	pwFile := fs.String("password-file", "", "password file")
	fs.Parse(args)
	f, ch, err := loadChange(*path)
	if err != nil {
		return err
	}
	pw, err := password(*pwFile, false)
	if err != nil {
		return err
	}
	key, err := pq.LoadKeyFile(*keyFile, pw)
	if err != nil {
		return err
	}
	for _, a := range ch.Approvals {
		if a.Signer == key.Address() {
			return fmt.Errorf("%s already approved", key.Address())
		}
	}
	sig, err := key.Sign(types.DomainValset, ch.SignBytes(new(big.Int).SetUint64(f.ChainID)))
	if err != nil {
		return err
	}
	ch.Approvals = append(ch.Approvals, types.ValsetApproval{Signer: key.Address(), Sig: sig})
	if err := saveChange(*path, f, ch); err != nil {
		return err
	}
	fmt.Printf("approved by %s (%d approvals)\n", key.Address(), len(ch.Approvals))
	return nil
}

func cmdValsetSubmit(args []string) error {
	fs := flag.NewFlagSet("valset-submit", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	path := fs.String("change", "change.json", "change file")
	keyFile := fs.String("key", "", "funded account keystore paying the fee")
	pwFile := fs.String("password-file", "", "password file")
	wait := fs.Bool("wait", false, "wait for inclusion")
	fs.Parse(args)
	f, ch, err := loadChange(*path)
	if err != nil {
		return err
	}
	data, _ := rlp.EncodeToBytes(ch)
	pw, err := password(*pwFile, false)
	if err != nil {
		return err
	}
	key, err := pq.LoadKeyFile(*keyFile, pw)
	if err != nil {
		return err
	}
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	gp, err := c.GasPrice(ctx)
	if err != nil {
		return err
	}
	nonce, err := c.PendingNonce(ctx, key.Address())
	if err != nil {
		return err
	}
	to := types.ValidatorSysAddress
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: new(big.Int).SetUint64(f.ChainID), Nonce: nonce,
		GasPrice: gp, Gas: core.IntrinsicGas(data), To: &to, Data: data}), key)
	if err != nil {
		return err
	}
	if _, err := c.SendTransaction(ctx, tx); err != nil {
		return err
	}
	fmt.Printf("submitted %s change (%d approvals): tx %s, %d bytes\n", f.Op, len(ch.Approvals), tx.Hash(), tx.Size())
	if *wait {
		wctx, wc := context.WithTimeout(context.Background(), time.Minute)
		defer wc()
		r, err := c.WaitReceipt(wctx, tx.Hash())
		if err != nil {
			return err
		}
		fmt.Printf("included in block %v; takes effect at the next epoch\n", r["blockNumber"])
	}
	return nil
}
