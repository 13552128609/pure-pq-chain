package core

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Gas schedule (M1: native transfers only).
const (
	TxBaseGas        = 21000 // same as Ethereum
	SigVerifyGas     = 3000  // surcharge for SLH-DSA verification
	TxDataZeroGas    = 4
	TxDataNonZeroGas = 16
	MaxBlockSize     = 4 * 1024 * 1024
)

// Rules are the go-ethereum state rules we run under (EIP-158 empty-account
// cleanup etc.). There is no PoW/PoS fork history: everything is active.
var Rules = params.Rules{
	IsHomestead: true, IsEIP150: true, IsEIP155: true, IsEIP158: true,
	IsByzantium: true, IsConstantinople: true, IsPetersburg: true, IsIstanbul: true,
	IsBerlin: true, IsLondon: true, IsMerge: true, IsShanghai: true, IsCancun: true,
}

var (
	ErrNonceTooLow       = errors.New("nonce too low")
	ErrNonceTooHigh      = errors.New("nonce too high")
	ErrInsufficientFunds = errors.New("insufficient funds for gas * price + value")
	ErrIntrinsicGas      = errors.New("intrinsic gas too low")
	ErrGasPriceTooLow    = errors.New("gas price below minimum")
	ErrGasLimitReached   = errors.New("block gas limit reached")
	ErrContractsDisabled = errors.New("contract creation/calls not enabled yet (M1: native transfers only)")
)

// IntrinsicGas returns the minimum gas a transaction needs.
func IntrinsicGas(data []byte) uint64 {
	g := uint64(TxBaseGas + SigVerifyGas)
	for _, b := range data {
		if b == 0 {
			g += TxDataZeroGas
		} else {
			g += TxDataNonZeroGas
		}
	}
	return g
}

// ValidateTxStateless runs the checks that need no state and no signature.
func ValidateTxStateless(cfg *Config, tx *types.Transaction) error {
	if err := tx.SanityCheck(); err != nil {
		return err
	}
	if tx.ChainID().Cmp(cfg.ChainID) != 0 {
		return types.ErrWrongChainID
	}
	isSys := tx.To() != nil && *tx.To() == types.ValidatorSysAddress
	if tx.To() == nil || (tx.DataLen() > 0 && !isSys) {
		return ErrContractsDisabled
	}
	if isSys && tx.Value().Sign() != 0 {
		return errors.New("validator change must not carry value")
	}
	if tx.Gas() < IntrinsicGas(tx.Data()) {
		return ErrIntrinsicGas
	}
	if tx.GasPrice().Cmp(cfg.MinGasPrice) < 0 {
		return ErrGasPriceTooLow
	}
	return nil
}

// BlockContext carries the consensus context a block executes in.
type BlockContext struct {
	Cfg     *Config
	Valset  *ValidatorSet           // validator set of the block's epoch
	Epoch   uint64                  // the block's epoch
	Pending []types.ValidatorChange // changes accepted earlier in this epoch (appended to)
}

// ApplyTransaction executes one transaction against statedb. On error the
// state is left untouched and the transaction must not be included.
func ApplyTransaction(ctx *BlockContext, db *state.StateDB, header *types.Header, tx *types.Transaction, cumGas *uint64) (*types.Receipt, error) {
	cfg := ctx.Cfg
	if err := ValidateTxStateless(cfg, tx); err != nil {
		return nil, err
	}
	var change *types.ValidatorChange
	if *tx.To() == types.ValidatorSysAddress {
		change = new(types.ValidatorChange)
		if err := rlp.DecodeBytes(tx.Data(), change); err != nil {
			return nil, fmt.Errorf("bad validator change payload: %w", err)
		}
		if err := ctx.Valset.VerifyChange(cfg.ChainID, ctx.Epoch, change, ctx.Pending); err != nil {
			return nil, err
		}
	}
	if *cumGas+tx.Gas() > header.GasLimit {
		return nil, ErrGasLimitReached
	}
	// Cheap state checks before the expensive signature check.
	from := tx.From()
	nonce := db.GetNonce(from)
	switch {
	case tx.Nonce() < nonce:
		return nil, fmt.Errorf("%w: tx %d state %d", ErrNonceTooLow, tx.Nonce(), nonce)
	case tx.Nonce() > nonce:
		return nil, fmt.Errorf("%w: tx %d state %d", ErrNonceTooHigh, tx.Nonce(), nonce)
	}
	cost, overflow := uint256.FromBig(tx.Cost())
	if overflow || db.GetBalance(from).Cmp(cost) < 0 {
		return nil, ErrInsufficientFunds
	}
	if _, err := tx.Verify(cfg.ChainID); err != nil {
		return nil, err
	}

	price := uint256.MustFromBig(tx.GasPrice())
	value := uint256.MustFromBig(tx.Value())
	gasUsed := IntrinsicGas(tx.Data())

	// Buy all gas up front, transfer, refund the unused part, pay the proposer.
	buy := new(uint256.Int).Mul(price, uint256.NewInt(tx.Gas()))
	db.SubBalance(from, buy, tracing.BalanceDecreaseGasBuy)
	db.SetNonce(from, nonce+1, tracing.NonceChangeEoACall)

	to := *tx.To()
	db.SubBalance(from, value, tracing.BalanceChangeTransfer)
	db.AddBalance(to, value, tracing.BalanceChangeTransfer)

	refund := new(uint256.Int).Mul(price, uint256.NewInt(tx.Gas()-gasUsed))
	db.AddBalance(from, refund, tracing.BalanceIncreaseGasReturn)
	fee := new(uint256.Int).Mul(price, uint256.NewInt(gasUsed))
	db.AddBalance(header.Proposer, fee, tracing.BalanceIncreaseRewardTransactionFee)
	db.Finalise(Rules)
	if change != nil {
		ctx.Pending = append(ctx.Pending, *change)
	}

	*cumGas += gasUsed
	return &types.Receipt{
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: *cumGas,
		GasUsed:           gasUsed,
		TxHash:            tx.Hash(),
		From:              from,
		To:                &to,
	}, nil
}

// ProcessBlock re-executes every transaction of block on db. Any invalid
// transaction makes the whole block invalid.
func ProcessBlock(ctx *BlockContext, db *state.StateDB, block *types.Block) (types.Receipts, uint64, error) {
	header := block.Header()
	var (
		receipts types.Receipts
		cumGas   uint64
		seen     = map[common.Hash]bool{}
	)
	for i, tx := range block.Transactions() {
		if seen[tx.Hash()] {
			return nil, 0, fmt.Errorf("duplicate tx %s", tx.Hash())
		}
		seen[tx.Hash()] = true
		r, err := ApplyTransaction(ctx, db, header, tx, &cumGas)
		if err != nil {
			return nil, 0, fmt.Errorf("tx %d (%s): %w", i, tx.Hash(), err)
		}
		receipts = append(receipts, r)
	}
	return receipts, cumGas, nil
}
