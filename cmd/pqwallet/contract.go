package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/client"
	"github.com/wanchain/pure-pq-chain/contracts"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

type txFlags struct {
	url, keyFile, pwFile *string
	wait                 *bool
}

func addTxFlags(fs *flag.FlagSet) txFlags {
	return txFlags{
		url:     fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL"),
		keyFile: fs.String("key", "", "sender keystore file"),
		pwFile:  fs.String("password-file", "", "password file"),
		wait:    fs.Bool("wait", true, "wait for the receipt"),
	}
}

// send signs and submits a tx, optionally waiting; returns the receipt (or nil).
func (f txFlags) send(to *common.Address, data []byte, value *big.Int) (map[string]interface{}, error) {
	pw, err := password(*f.pwFile, false)
	if err != nil {
		return nil, err
	}
	key, err := pq.LoadKeyFile(*f.keyFile, pw)
	if err != nil {
		return nil, err
	}
	c, ctx, cancel, err := dial(*f.url)
	if err != nil {
		return nil, err
	}
	defer cancel()
	tx, err := c.SendTx(ctx, key, to, data, value, 0)
	if err != nil {
		return nil, err
	}
	fmt.Printf("tx:   %s (gas limit %d, %d bytes)\n", tx.Hash(), tx.Gas(), tx.Size())
	if !*f.wait {
		return nil, nil
	}
	r, err := c.WaitReceipt(ctx, tx.Hash())
	if err != nil {
		return nil, err
	}
	fmt.Printf("mined in block %v, status %v, gas used %v\n", r["blockNumber"], r["status"], r["gasUsed"])
	if r["status"] != "0x1" {
		return r, fmt.Errorf("transaction reverted")
	}
	return r, nil
}

func callView(url string, to common.Address, a *abi.ABI, method string, args ...interface{}) ([]interface{}, error) {
	data, err := a.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	c, ctx, cancel, err := dial(url)
	if err != nil {
		return nil, err
	}
	defer cancel()
	out, err := c.CallContract(ctx, common.Address{}, to, data)
	if err != nil {
		return nil, err
	}
	return a.Unpack(method, out)
}

func needAddr(name, v string) (common.Address, error) {
	if !common.IsHexAddress(v) {
		return common.Address{}, fmt.Errorf("--%s must be an address", name)
	}
	return common.HexToAddress(v), nil
}

// cmdDeploy deploys any solc artifact ({abi, bin} JSON, e.g. contracts/build/X.json).
// Constructor arguments are given as a JSON array matching the ABI.
func cmdDeploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	tf := addTxFlags(fs)
	art := fs.String("artifact", "", "solc artifact JSON with abi and bin")
	ctorArgs := fs.String("args", "[]", "constructor arguments as a JSON array")
	fs.Parse(args)
	raw, err := os.ReadFile(*art)
	if err != nil {
		return err
	}
	var f struct {
		ABI json.RawMessage `json:"abi"`
		Bin string          `json:"bin"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	a, err := abi.JSON(bytesReader(f.ABI))
	if err != nil {
		return err
	}
	data := common.FromHex(f.Bin)
	if len(a.Constructor.Inputs) > 0 {
		vals, err := parseArgs(a.Constructor.Inputs, *ctorArgs)
		if err != nil {
			return err
		}
		enc, err := a.Pack("", vals...)
		if err != nil {
			return err
		}
		data = append(data, enc...)
	}
	r, err := tf.send(nil, data, nil)
	if r != nil {
		fmt.Printf("contract: %v\n", r["contractAddress"])
	}
	return err
}

func cmdToken(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: token deploy|factory|create|transfer|balance|info ...")
	}
	tok := contracts.MustLoad("PQToken")
	fac := contracts.MustLoad("TokenFactory")
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("token "+sub, flag.ExitOnError)
	tf := addTxFlags(fs)
	token := fs.String("token", "", "token contract address")
	factory := fs.String("factory", "", "TokenFactory address")
	name := fs.String("name", "", "token name")
	symbol := fs.String("symbol", "", "token symbol")
	supply := fs.String("supply", "", "total supply in whole tokens (18 decimals)")
	to := fs.String("to", "", "recipient")
	amount := fs.String("amount", "", "amount in whole tokens (decimals allowed)")
	fs.Parse(args)

	switch sub {
	case "deploy": // deploy a PQToken directly; supply minted to the sender
		sup, err := client.ParseCoin(*supply)
		if err != nil {
			return fmt.Errorf("--supply: %w", err)
		}
		owner, err := keyAddress(*tf.keyFile)
		if err != nil {
			return err
		}
		data, err := tok.DeployData(*name, *symbol, sup, owner)
		if err != nil {
			return err
		}
		r, err := tf.send(nil, data, nil)
		if r != nil {
			fmt.Printf("token: %v (%s, %s, supply %s)\n", r["contractAddress"], *name, *symbol, *supply)
		}
		return err
	case "factory": // deploy a TokenFactory
		r, err := tf.send(nil, fac.Bin, nil)
		if r != nil {
			fmt.Printf("factory: %v\n", r["contractAddress"])
		}
		return err
	case "create": // issue a token through the factory
		fa, err := needAddr("factory", *factory)
		if err != nil {
			return err
		}
		sup, err := client.ParseCoin(*supply)
		if err != nil {
			return fmt.Errorf("--supply: %w", err)
		}
		data, _ := fac.ABI.Pack("createToken", *name, *symbol, sup)
		r, err := tf.send(&fa, data, nil)
		if r != nil {
			if logs, ok := r["logs"].([]interface{}); ok {
				for _, l := range logs {
					lm := l.(map[string]interface{})
					topics := lm["topics"].([]interface{})
					if len(topics) > 1 && topics[0] == fac.ABI.Events["TokenCreated"].ID.Hex() {
						fmt.Printf("token: %s\n", common.HexToAddress(topics[1].(string)))
					}
				}
			}
		}
		return err
	case "transfer":
		ta, err := needAddr("token", *token)
		if err != nil {
			return err
		}
		ra, err := needAddr("to", *to)
		if err != nil {
			return err
		}
		amt, err := client.ParseCoin(*amount)
		if err != nil {
			return fmt.Errorf("--amount: %w", err)
		}
		data, _ := tok.ABI.Pack("transfer", ra, amt)
		_, err = tf.send(&ta, data, nil)
		return err
	case "balance":
		ta, err := needAddr("token", *token)
		if err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: token balance --token ADDR HOLDER")
		}
		holder, err := needAddr("holder", fs.Arg(0))
		if err != nil {
			return err
		}
		out, err := callView(*tf.url, ta, &tok.ABI, "balanceOf", holder)
		if err != nil {
			return err
		}
		sym, _ := callView(*tf.url, ta, &tok.ABI, "symbol")
		fmt.Printf("%s %v\n", client.FormatCoin(out[0].(*big.Int)), first(sym))
		return nil
	case "info":
		ta, err := needAddr("token", *token)
		if err != nil {
			return err
		}
		for _, m := range []string{"name", "symbol", "decimals", "totalSupply"} {
			out, err := callView(*tf.url, ta, &tok.ABI, m)
			if err != nil {
				return err
			}
			v := out[0]
			if b, ok := v.(*big.Int); ok {
				v = client.FormatCoin(b)
			}
			fmt.Printf("%-12s %v\n", m+":", v)
		}
		return nil
	}
	return fmt.Errorf("unknown token subcommand %q", sub)
}

func first(v []interface{}) interface{} {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func keyAddress(path string) (common.Address, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return common.Address{}, err
	}
	return pq.KeyFileAddress(data)
}
