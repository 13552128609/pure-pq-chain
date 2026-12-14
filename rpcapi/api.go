// Package rpcapi exposes an Ethereum-style JSON-RPC subset (eth_*, net_*,
// web3_*) plus PQ-specific pq_* methods, served by go-ethereum's rpc server.
package rpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/wanchain/pure-pq-chain/consensus"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/txpool"
)

const ClientVersion = "pqchain/v0.1.0-m1"

// Backend is what the API needs from the node.
type Backend struct {
	Chain  *core.BlockChain
	Pool   *txpool.Pool
	Engine interface{ Status() consensus.Status } // nil on non-validators
}

// NewServer registers all namespaces on a fresh rpc.Server.
func NewServer(b *Backend) (*rpc.Server, error) {
	srv := rpc.NewServer()
	for ns, api := range map[string]interface{}{
		"eth":  &EthAPI{b},
		"net":  &NetAPI{b},
		"web3": &Web3API{},
		"pq":   &PQAPI{b},
	} {
		if err := srv.RegisterName(ns, api); err != nil {
			return nil, err
		}
	}
	return srv, nil
}

type EthAPI struct{ b *Backend }

func (api *EthAPI) ChainId() *hexutil.Big {
	return (*hexutil.Big)(api.b.Chain.Config().ChainID)
}

func (api *EthAPI) BlockNumber() hexutil.Uint64 {
	return hexutil.Uint64(api.b.Chain.CurrentBlock().Number())
}

func (api *EthAPI) GasPrice() *hexutil.Big {
	return (*hexutil.Big)(api.b.Chain.Config().MinGasPrice)
}

func (api *EthAPI) blockAt(n rpc.BlockNumber) (*types.Block, error) {
	switch n {
	case rpc.LatestBlockNumber, rpc.PendingBlockNumber, rpc.SafeBlockNumber, rpc.FinalizedBlockNumber:
		return api.b.Chain.CurrentBlock(), nil
	case rpc.EarliestBlockNumber:
		return api.b.Chain.GetBlockByNumber(0), nil
	}
	if n < 0 {
		return nil, fmt.Errorf("unsupported block tag %d", n)
	}
	b := api.b.Chain.GetBlockByNumber(uint64(n))
	if b == nil {
		if err := api.b.Chain.CheckAvailable(uint64(n)); err != nil {
			return nil, err // deleted on this pruned node (code 4444)
		}
		return nil, errors.New("block not found")
	}
	return b, nil
}

func (api *EthAPI) GetBalance(addr common.Address, n rpc.BlockNumber) (*hexutil.Big, error) {
	b, err := api.blockAt(n)
	if err != nil {
		return nil, err
	}
	st, err := api.b.Chain.StateAt(b.StateRoot())
	if err != nil {
		return nil, err
	}
	return (*hexutil.Big)(st.GetBalance(addr).ToBig()), nil
}

func (api *EthAPI) GetTransactionCount(addr common.Address, n rpc.BlockNumber) (hexutil.Uint64, error) {
	if n == rpc.PendingBlockNumber {
		nonce, err := api.b.Pool.PendingNonce(addr)
		return hexutil.Uint64(nonce), err
	}
	b, err := api.blockAt(n)
	if err != nil {
		return 0, err
	}
	st, err := api.b.Chain.StateAt(b.StateRoot())
	if err != nil {
		return 0, err
	}
	return hexutil.Uint64(st.GetNonce(addr)), nil
}

func (api *EthAPI) GetCode(addr common.Address, n rpc.BlockNumber) (hexutil.Bytes, error) {
	b, err := api.blockAt(n)
	if err != nil {
		return nil, err
	}
	code, err := api.b.Chain.GetCode(addr, b)
	return code, err
}

func (api *EthAPI) GetStorageAt(addr common.Address, key common.Hash, n rpc.BlockNumber) (hexutil.Bytes, error) {
	b, err := api.blockAt(n)
	if err != nil {
		return nil, err
	}
	v, err := api.b.Chain.GetStorageAt(addr, key, b)
	return v[:], err
}

// CallArgs mirrors Ethereum's transaction call object.
type CallArgs struct {
	From     *common.Address `json:"from"`
	To       *common.Address `json:"to"`
	Gas      *hexutil.Uint64 `json:"gas"`
	GasPrice *hexutil.Big    `json:"gasPrice"`
	Value    *hexutil.Big    `json:"value"`
	Data     *hexutil.Bytes  `json:"data"`
	Input    *hexutil.Bytes  `json:"input"`
}

func (a CallArgs) msg() core.CallMsg {
	m := core.CallMsg{To: a.To}
	if a.From != nil {
		m.From = *a.From
	}
	if a.Gas != nil {
		m.Gas = uint64(*a.Gas)
	}
	if a.Value != nil {
		m.Value = (*big.Int)(a.Value)
	}
	if a.Input != nil {
		m.Data = *a.Input
	} else if a.Data != nil {
		m.Data = *a.Data
	}
	return m
}

// revertError carries revert data the way go-ethereum clients expect.
type revertError struct {
	msg  string
	data string
}

func (e *revertError) Error() string          { return e.msg }
func (e *revertError) ErrorCode() int         { return 3 }
func (e *revertError) ErrorData() interface{} { return e.data }

func (api *EthAPI) Call(ctx context.Context, args CallArgs, n *rpc.BlockNumber) (hexutil.Bytes, error) {
	bn := rpc.LatestBlockNumber
	if n != nil {
		bn = *n
	}
	b, err := api.blockAt(bn)
	if err != nil {
		return nil, err
	}
	msg := args.msg()
	msg.Ctx = ctx
	res, err := api.b.Chain.Call(msg, b)
	if err != nil {
		return nil, err
	}
	if res.Err != nil {
		if errors.Is(res.Err, vm.ErrExecutionReverted) {
			msg := "execution reverted"
			if reason, e := abi.UnpackRevert(res.Return); e == nil {
				msg += ": " + reason
			}
			return nil, &revertError{msg: msg, data: hexutil.Encode(res.Return)}
		}
		return nil, res.Err
	}
	return res.Return, nil
}

func (api *EthAPI) EstimateGas(ctx context.Context, args CallArgs, n *rpc.BlockNumber) (hexutil.Uint64, error) {
	msg := args.msg()
	msg.Ctx = ctx
	g, err := api.b.Chain.EstimateGas(msg)
	var re *core.RevertError
	if errors.As(err, &re) {
		return 0, &revertError{msg: re.Error(), data: hexutil.Encode(re.Data)}
	}
	return hexutil.Uint64(g), err
}

// FilterArgs is the eth_getLogs filter object.
type FilterArgs struct {
	FromBlock *rpc.BlockNumber  `json:"fromBlock"`
	ToBlock   *rpc.BlockNumber  `json:"toBlock"`
	BlockHash *common.Hash      `json:"blockHash"`
	Address   json.RawMessage   `json:"address"`
	Topics    []json.RawMessage `json:"topics"`
}

func (api *EthAPI) resolve(n *rpc.BlockNumber, def uint64) uint64 {
	if n == nil || *n < 0 {
		return def
	}
	return uint64(*n)
}

func (api *EthAPI) GetLogs(ctx context.Context, f FilterArgs) ([]*gethtypes.Log, error) {
	head := api.b.Chain.CurrentBlock().Number()
	q := core.FilterQuery{From: api.resolve(f.FromBlock, head), To: api.resolve(f.ToBlock, head), Ctx: ctx}
	if f.BlockHash != nil {
		b := api.b.Chain.GetBlockByHash(*f.BlockHash)
		if b == nil {
			return nil, errors.New("unknown block")
		}
		q.From, q.To = b.Number(), b.Number()
	}
	if q.To > head {
		q.To = head
	}
	if len(f.Address) > 0 && string(f.Address) != "null" {
		var one common.Address
		if json.Unmarshal(f.Address, &one) == nil {
			q.Addresses = []common.Address{one}
		} else if err := json.Unmarshal(f.Address, &q.Addresses); err != nil {
			return nil, errors.New("invalid address filter")
		}
	}
	for _, raw := range f.Topics {
		var set []common.Hash
		if len(raw) > 0 && string(raw) != "null" {
			var one common.Hash
			if json.Unmarshal(raw, &one) == nil {
				set = []common.Hash{one}
			} else if err := json.Unmarshal(raw, &set); err != nil {
				return nil, errors.New("invalid topic filter")
			}
		}
		q.Topics = append(q.Topics, set)
	}
	logs, err := api.b.Chain.GetLogs(q)
	if logs == nil {
		logs = []*gethtypes.Log{}
	}
	return logs, err
}

func (api *EthAPI) SendRawTransaction(ctx context.Context, raw hexutil.Bytes) (common.Hash, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return common.Hash{}, err
	}
	if err := api.b.Pool.Add(tx); err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), nil
}

func (api *EthAPI) GetBlockByNumber(n rpc.BlockNumber, full bool) (map[string]interface{}, error) {
	b, err := api.blockAt(n)
	if err != nil {
		var pruned *core.HistoryPrunedError
		if errors.As(err, &pruned) {
			return nil, err // exists but this node deleted it: say so, not null
		}
		return nil, nil // Ethereum convention: null for unknown blocks
	}
	return marshalBlock(b, full), nil
}

func (api *EthAPI) GetBlockByHash(h common.Hash, full bool) map[string]interface{} {
	b := api.b.Chain.GetBlockByHash(h)
	if b == nil {
		return nil
	}
	return marshalBlock(b, full)
}

// GetTransactionByHash also returns the full post-quantum signature, which the
// block methods leave out (several KB per transaction).
func (api *EthAPI) GetTransactionByHash(h common.Hash) map[string]interface{} {
	var m map[string]interface{}
	var tx *types.Transaction
	if t, b, idx := api.b.Chain.GetTransaction(h); t != nil {
		tx, m = t, marshalTx(t, b, idx)
	} else if t := api.b.Pool.Get(h); t != nil {
		tx, m = t, marshalTx(t, nil, 0)
	} else {
		return nil
	}
	m["signature"] = hexutil.Bytes(tx.Signature())
	return m
}

func (api *EthAPI) GetTransactionReceipt(h common.Hash) map[string]interface{} {
	r := api.b.Chain.GetReceipt(h)
	if r == nil {
		return nil
	}
	return map[string]interface{}{
		"transactionHash":   r.TxHash,
		"transactionIndex":  hexutil.Uint64(r.TxIndex),
		"blockHash":         r.BlockHash,
		"blockNumber":       hexutil.Uint64(r.BlockNumber),
		"from":              r.From,
		"to":                r.To,
		"gasUsed":           hexutil.Uint64(r.GasUsed),
		"cumulativeGasUsed": hexutil.Uint64(r.CumulativeGasUsed),
		"effectiveGasPrice": hexutil.Uint64(r.GasPrice),
		"status":            hexutil.Uint64(r.Status),
		"contractAddress":   contractAddr(r),
		"logs":              logsOrEmpty(r.Logs),
		"logsBloom":         gethtypes.CreateBloom(&gethtypes.Receipt{Logs: r.Logs}),
		"type":              hexutil.Uint64(0),
	}
}

func marshalTx(tx *types.Transaction, b *types.Block, idx uint64) map[string]interface{} {
	m := map[string]interface{}{
		"hash":      tx.Hash(),
		"nonce":     hexutil.Uint64(tx.Nonce()),
		"from":      tx.From(),
		"to":        tx.To(),
		"value":     (*hexutil.Big)(tx.Value()),
		"gas":       hexutil.Uint64(tx.Gas()),
		"gasPrice":  (*hexutil.Big)(tx.GasPrice()),
		"input":     hexutil.Bytes(tx.Data()),
		"chainId":   (*hexutil.Big)(tx.ChainID()),
		"type":      hexutil.Uint64(0),
		"sigAlg":    tx.Alg().String(),
		"publicKey": hexutil.Bytes(tx.PubKey()),
		"sigSize":   hexutil.Uint64(len(tx.Signature())),
		"size":      hexutil.Uint64(tx.Size()),

		"blockHash": nil, "blockNumber": nil, "transactionIndex": nil,
	}
	if b != nil {
		m["blockHash"] = b.Hash()
		m["blockNumber"] = hexutil.Uint64(b.Number())
		m["transactionIndex"] = hexutil.Uint64(idx)
	}
	return m
}

func marshalBlock(b *types.Block, full bool) map[string]interface{} {
	h := b.Header()
	txs := make([]interface{}, 0, len(b.Transactions()))
	for i, tx := range b.Transactions() {
		if full {
			txs = append(txs, marshalTx(tx, b, uint64(i)))
		} else {
			txs = append(txs, tx.Hash())
		}
	}
	s := b.Seal()
	return map[string]interface{}{
		"number":           hexutil.Uint64(h.Number),
		"hash":             b.Hash(),
		"parentHash":       h.ParentHash,
		"timestamp":        hexutil.Uint64(h.Time),
		"miner":            h.Proposer,
		"stateRoot":        h.StateRoot,
		"transactionsRoot": h.TxRoot,
		"receiptsRoot":     h.ReceiptRoot,
		"gasLimit":         hexutil.Uint64(h.GasLimit),
		"gasUsed":          hexutil.Uint64(h.GasUsed),
		"extraData":        hexutil.Bytes(h.Extra),
		"parentSigners":    hexutil.Bytes(h.ParentSigners),
		"size":             hexutil.Uint64(b.Size()),
		"transactions":     txs,
		"seal":             sealJSON(s),
	}
}

type NetAPI struct{ b *Backend }

func (api *NetAPI) Version() string {
	return api.b.Chain.Config().ChainID.String()
}

type Web3API struct{}

func (Web3API) ClientVersion() string { return ClientVersion }

func contractAddr(r *types.Receipt) interface{} {
	if r.ContractAddress == (common.Address{}) {
		return nil
	}
	return r.ContractAddress
}

func logsOrEmpty(l []*gethtypes.Log) []*gethtypes.Log {
	if l == nil {
		return []*gethtypes.Log{}
	}
	return l
}

// sealJSON is null for committed blocks, whose seal is pruned after commit.
func sealJSON(s types.Seal) interface{} {
	if len(s.Sig) == 0 {
		return nil
	}
	return map[string]interface{}{"alg": pqAlgName(s.Alg), "publicKey": hexutil.Bytes(s.PubKey), "sigSize": hexutil.Uint64(len(s.Sig))}
}
