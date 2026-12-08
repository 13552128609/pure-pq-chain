package core

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	gcore "github.com/ethereum/go-ethereum/core"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// CallMsg is a read-only message for eth_call / eth_estimateGas.
type CallMsg struct {
	From  common.Address
	To    *common.Address
	Gas   uint64 // 0 = block gas limit
	Value *big.Int
	Data  []byte
	// Ctx, when set, aborts the simulation once it is done (RPC timeout or
	// client gone); the call then fails with ErrCallAborted.
	Ctx context.Context
}

// ErrCallAborted is returned when CallMsg.Ctx ended before the call finished.
var ErrCallAborted = errors.New("execution aborted (timeout or request cancelled)")

// CallResult is the outcome of a simulated message.
type CallResult struct {
	Return  []byte
	GasUsed uint64 // including the SLH-DSA surcharge, as a real tx would pay
	Err     error  // EVM error (e.g. execution reverted); Return holds revert data
}

// Call simulates msg on top of block b's state without changing anything.
// Gas is free (price 0) so the caller needs no balance for fees.
func (bc *BlockChain) Call(msg CallMsg, b *types.Block) (*CallResult, error) {
	bc.life.RLock() // Close waits for us (we execute outside bc.mu)
	defer bc.life.RUnlock()
	if bc.closed {
		return nil, ErrChainClosed
	}
	if b == nil {
		b = bc.CurrentBlock()
	}
	sdb, err := bc.StateAt(b.StateRoot())
	if err != nil {
		return nil, err
	}
	bc.mu.RLock()
	ctx, err := bc.blockContext(b.Number() + 1)
	bc.mu.RUnlock()
	if err != nil {
		// A historical block in an older epoch: the EVM does not need the set.
		ctx = &BlockContext{Cfg: bc.cfg, EVMConfig: bc.evmConfig, GetHash: bc.getHashFn(b.Number() + 1)}
	}
	h := b.Header()
	header := &types.Header{ParentHash: b.Hash(), Number: h.Number + 1, Time: h.Time + bc.cfg.BlockPeriod,
		Proposer: h.Proposer, GasLimit: h.GasLimit}
	gas := msg.Gas
	if gas == 0 || gas > h.GasLimit {
		gas = h.GasLimit
	}
	if gas <= SigVerifyGas {
		return nil, ErrIntrinsicGas
	}
	value := new(uint256.Int)
	if msg.Value != nil {
		var overflow bool
		if value, overflow = uint256.FromBig(msg.Value); overflow {
			return nil, errors.New("value overflow")
		}
	}
	zero := new(uint256.Int)
	m := &gcore.Message{To: msg.To, From: msg.From, Nonce: sdb.GetNonce(msg.From), Value: value, Data: msg.Data,
		GasLimit: gas - SigVerifyGas, GasPrice: zero, GasFeeCap: zero, GasTipCap: zero}
	evm := newEVM(ctx, sdb, header)
	evm.SetTxContext(gcore.NewEVMTxContext(m))
	if msg.Ctx != nil {
		if msg.Ctx.Err() != nil {
			return nil, ErrCallAborted
		}
		stop := context.AfterFunc(msg.Ctx, evm.Cancel)
		defer stop()
	}
	res, err := gcore.ApplyMessage(evm, m, gcore.NewGasPool(gas))
	if evm.Cancelled() {
		return nil, ErrCallAborted
	}
	if err != nil {
		return nil, err
	}
	out := &CallResult{GasUsed: res.UsedGas + SigVerifyGas, Err: res.Err}
	if res.Err != nil {
		out.Return = res.Revert()
	} else {
		out.Return = res.Return()
	}
	return out, nil
}

// EstimateGas binary-searches the smallest gas limit with which msg succeeds.
func (bc *BlockChain) EstimateGas(msg CallMsg) (uint64, error) {
	head := bc.CurrentBlock()
	hi := head.Header().GasLimit
	if msg.Gas != 0 && msg.Gas < hi {
		hi = msg.Gas
	}
	msg.Gas = hi
	res, err := bc.Call(msg, head)
	if err != nil {
		return 0, err
	}
	if res.Err != nil {
		if errors.Is(res.Err, vm.ErrExecutionReverted) {
			return 0, &RevertError{Reason: revertReason(res.Return), Data: res.Return}
		}
		return 0, res.Err
	}
	lo := res.GasUsed - 1
	if base := TxIntrinsicGas(msg.Data, msg.To); lo < base-1 {
		lo = base - 1
	}
	for lo+1 < hi {
		mid := (lo + hi) / 2
		msg.Gas = mid
		r, err := bc.Call(msg, head)
		if errors.Is(err, ErrCallAborted) {
			return 0, err
		}
		if err != nil || r.Err != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi, nil
}

// RevertError reports an EVM revert with its raw revert data, so RPC can
// return it the way Ethereum clients (ethers, viem) expect (code 3 + data).
type RevertError struct {
	Reason string
	Data   []byte
}

func (e *RevertError) Error() string { return "execution reverted: " + e.Reason }

func revertReason(data []byte) string {
	if reason, err := abiUnpackRevert(data); err == nil {
		return reason
	}
	return fmt.Sprintf("0x%x", data)
}

// GetCode / GetStorageAt read contract state at a block.
func (bc *BlockChain) GetCode(addr common.Address, b *types.Block) ([]byte, error) {
	sdb, err := bc.StateAt(b.StateRoot())
	if err != nil {
		return nil, err
	}
	return sdb.GetCode(addr), nil
}

func (bc *BlockChain) GetStorageAt(addr common.Address, key common.Hash, b *types.Block) (common.Hash, error) {
	sdb, err := bc.StateAt(b.StateRoot())
	if err != nil {
		return common.Hash{}, err
	}
	return sdb.GetState(addr, key), nil
}

// FilterQuery selects logs (eth_getLogs).
type FilterQuery struct {
	From, To  uint64
	Addresses []common.Address
	Topics    [][]common.Hash // per position: any-of; empty = wildcard
	Ctx       context.Context // optional: stop scanning once done
}

const (
	// MaxLogRange bounds a single eth_getLogs scan (in blocks).
	MaxLogRange = 10000
	// MaxLogResults bounds the number of logs one eth_getLogs may return.
	MaxLogResults = 10000
)

// GetLogs scans receipts in [From, To] for matching logs.
func (bc *BlockChain) GetLogs(q FilterQuery) ([]*gethtypes.Log, error) {
	if q.To < q.From {
		return nil, errors.New("invalid block range")
	}
	if q.To-q.From > MaxLogRange {
		return nil, fmt.Errorf("block range too large (max %d)", MaxLogRange)
	}
	// A range reaching into deleted history is an error, not an empty or
	// partial result that a client would take as "no such logs".
	if p := bc.pruned.Load(); p > 0 && q.To >= 1 && q.From <= p {
		return nil, &HistoryPrunedError{Oldest: p + 1}
	}
	var out []*gethtypes.Log
	head := bc.CurrentBlock().Number()
	for n := q.From; n <= q.To && n <= head; n++ {
		if q.Ctx != nil && n%64 == 0 && q.Ctx.Err() != nil {
			return nil, ErrCallAborted
		}
		b := bc.GetBlockByNumber(n)
		if b == nil {
			if err := bc.CheckAvailable(n); err != nil {
				return nil, err // pruned while we were scanning
			}
			return nil, fmt.Errorf("block %d missing from database", n)
		}
		for _, r := range bc.GetReceipts(b.Hash()) {
			for _, l := range r.Logs {
				if matchLog(l, q) {
					if len(out) == MaxLogResults {
						return nil, fmt.Errorf("query returned more than %d logs, narrow the block range or filter", MaxLogResults)
					}
					out = append(out, l)
				}
			}
		}
	}
	return out, nil
}

func matchLog(l *gethtypes.Log, q FilterQuery) bool {
	if len(q.Addresses) > 0 {
		ok := false
		for _, a := range q.Addresses {
			if a == l.Address {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if len(q.Topics) > len(l.Topics) {
		return false
	}
	for i, set := range q.Topics {
		if len(set) == 0 {
			continue
		}
		ok := false
		for _, t := range set {
			if t == l.Topics[i] {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func abiUnpackRevert(data []byte) (string, error) { return abi.UnpackRevert(data) }
