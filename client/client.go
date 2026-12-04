// Package client is a small typed JSON-RPC client for PQ-Chain nodes.
package client

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

type Client struct{ c *rpc.Client }

func Dial(url string) (*Client, error) {
	c, err := rpc.Dial(url)
	if err != nil {
		return nil, err
	}
	return &Client{c}, nil
}

func (c *Client) Close() { c.c.Close() }

func (c *Client) ChainID(ctx context.Context) (*big.Int, error) {
	var r hexutil.Big
	err := c.c.CallContext(ctx, &r, "eth_chainId")
	return (*big.Int)(&r), err
}

func (c *Client) GasPrice(ctx context.Context) (*big.Int, error) {
	var r hexutil.Big
	err := c.c.CallContext(ctx, &r, "eth_gasPrice")
	return (*big.Int)(&r), err
}

func (c *Client) BlockNumber(ctx context.Context) (uint64, error) {
	var r hexutil.Uint64
	err := c.c.CallContext(ctx, &r, "eth_blockNumber")
	return uint64(r), err
}

func (c *Client) Balance(ctx context.Context, a common.Address) (*big.Int, error) {
	var r hexutil.Big
	err := c.c.CallContext(ctx, &r, "eth_getBalance", a, "latest")
	return (*big.Int)(&r), err
}

func (c *Client) PendingNonce(ctx context.Context, a common.Address) (uint64, error) {
	var r hexutil.Uint64
	err := c.c.CallContext(ctx, &r, "eth_getTransactionCount", a, "pending")
	return uint64(r), err
}

func (c *Client) SendTransaction(ctx context.Context, tx *types.Transaction) (common.Hash, error) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return common.Hash{}, err
	}
	var h common.Hash
	err = c.c.CallContext(ctx, &h, "eth_sendRawTransaction", hexutil.Bytes(raw))
	return h, err
}

// Receipt returns the raw receipt object, or nil if not yet mined.
func (c *Client) Receipt(ctx context.Context, h common.Hash) (map[string]interface{}, error) {
	var r map[string]interface{}
	err := c.c.CallContext(ctx, &r, "eth_getTransactionReceipt", h)
	return r, err
}

// Call is a raw passthrough.
func (c *Client) Call(ctx context.Context, out interface{}, method string, args ...interface{}) error {
	return c.c.CallContext(ctx, out, method, args...)
}

// WaitReceipt polls until the tx is mined or ctx expires.
func (c *Client) WaitReceipt(ctx context.Context, h common.Hash) (map[string]interface{}, error) {
	for {
		r, err := c.Receipt(ctx, h)
		if err != nil {
			return nil, err
		}
		if r != nil {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Transfer builds, signs (SLH-DSA) and submits a native coin transfer.
// gasPrice nil = node's eth_gasPrice.
func (c *Client) Transfer(ctx context.Context, key *pq.PrivateKey, to common.Address, value, gasPrice *big.Int) (*types.Transaction, error) {
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	if gasPrice == nil {
		if gasPrice, err = c.GasPrice(ctx); err != nil {
			return nil, err
		}
	}
	nonce, err := c.PendingNonce(ctx, key.Address())
	if err != nil {
		return nil, err
	}
	tx, err := types.SignTx(types.NewTx(types.TxData{
		ChainID: chainID, Nonce: nonce, GasPrice: gasPrice, Gas: core.IntrinsicGas(nil), To: &to, Value: value,
	}), key)
	if err != nil {
		return nil, err
	}
	if _, err := c.SendTransaction(ctx, tx); err != nil {
		return nil, err
	}
	return tx, nil
}

// Coin has 18 decimals.
var coinUnit = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// ParseCoin parses a decimal coin amount ("1.5") into the smallest unit.
func ParseCoin(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") {
		return nil, errors.New("invalid amount")
	}
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > 18 {
		return nil, errors.New("amount has more than 18 decimals")
	}
	frac += strings.Repeat("0", 18-len(frac))
	v, ok := new(big.Int).SetString(whole+frac, 10)
	if !ok || (whole == "" && frac == strings.Repeat("0", 18)) {
		return nil, fmt.Errorf("invalid amount %q", s)
	}
	return v, nil
}

// FormatCoin renders the smallest unit as a decimal coin amount.
func FormatCoin(v *big.Int) string {
	q, r := new(big.Int).QuoRem(v, coinUnit, new(big.Int))
	if r.Sign() == 0 {
		return q.String()
	}
	frac := strings.TrimRight(fmt.Sprintf("%018s", r.String()), "0")
	return q.String() + "." + frac
}

// CallContract runs eth_call and returns the raw result.
func (c *Client) CallContract(ctx context.Context, from common.Address, to common.Address, data []byte) ([]byte, error) {
	var out hexutil.Bytes
	err := c.c.CallContext(ctx, &out, "eth_call", map[string]interface{}{
		"from": from, "to": to, "data": hexutil.Bytes(data)}, "latest")
	return out, err
}

// EstimateGas runs eth_estimateGas (to == nil: contract creation).
func (c *Client) EstimateGas(ctx context.Context, from common.Address, to *common.Address, data []byte, value *big.Int) (uint64, error) {
	args := map[string]interface{}{"from": from, "data": hexutil.Bytes(data)}
	if to != nil {
		args["to"] = *to
	}
	if value != nil {
		args["value"] = (*hexutil.Big)(value)
	}
	var g hexutil.Uint64
	err := c.c.CallContext(ctx, &g, "eth_estimateGas", args)
	return uint64(g), err
}

// SendTx builds, signs (SLH-DSA) and submits a transaction; gas 0 = estimate
// (+20% headroom). to == nil deploys a contract.
func (c *Client) SendTx(ctx context.Context, key *pq.PrivateKey, to *common.Address, data []byte, value *big.Int, gas uint64) (*types.Transaction, error) {
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	gp, err := c.GasPrice(ctx)
	if err != nil {
		return nil, err
	}
	if gas == 0 {
		g, err := c.EstimateGas(ctx, key.Address(), to, data, value)
		if err != nil {
			return nil, err
		}
		gas = g + g/5
	}
	nonce, err := c.PendingNonce(ctx, key.Address())
	if err != nil {
		return nil, err
	}
	tx, err := types.SignTx(types.NewTx(types.TxData{ChainID: chainID, Nonce: nonce, GasPrice: gp, Gas: gas,
		To: to, Value: value, Data: data}), key)
	if err != nil {
		return nil, err
	}
	if _, err := c.SendTransaction(ctx, tx); err != nil {
		return nil, err
	}
	return tx, nil
}
