package core

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	gcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Gas schedule. Execution gas follows Ethereum (Cancun) exactly; on top of
// it every transaction pays a fixed surcharge for SLH-DSA verification.
const (
	TxBaseGas    = 21000 // same as Ethereum
	SigVerifyGas = 3000  // surcharge for SLH-DSA verification
	MaxBlockSize = 4 * 1024 * 1024
)

// Rules are the go-ethereum fork rules we run under (Cancun, post-merge).
var Rules = EVMChainConfig(big.NewInt(1)).Rules(big.NewInt(0), true, 0)

var (
	ErrNonceTooLow       = errors.New("nonce too low")
	ErrNonceTooHigh      = errors.New("nonce too high")
	ErrInsufficientFunds = errors.New("insufficient funds for gas * price + value")
	ErrIntrinsicGas      = errors.New("intrinsic gas too low")
	ErrGasPriceTooLow    = errors.New("gas price below minimum")
	ErrGasLimitReached   = errors.New("block gas limit reached")
)

// TxIntrinsicGas is Ethereum's intrinsic gas (21000 / 53000 for creation,
// calldata, init-code words) plus the SLH-DSA surcharge.
func TxIntrinsicGas(data []byte, to *common.Address) uint64 {
	g, err := gcore.IntrinsicGas(data, nil, nil, common.Address{}, to, new(uint256.Int), Rules)
	if err != nil {
		return ^uint64(0)
	}
	return g + SigVerifyGas
}

// IntrinsicGas is TxIntrinsicGas for a call (non-creation) transaction.
func IntrinsicGas(data []byte) uint64 {
	to := common.Address{1}
	return TxIntrinsicGas(data, &to)
}

// ValidateTxStateless runs the checks that need no state and no signature.
func ValidateTxStateless(cfg *Config, tx *types.Transaction) error {
	if err := tx.SanityCheck(); err != nil {
		return err
	}
	if tx.ChainID().Cmp(cfg.ChainID) != 0 {
		return types.ErrWrongChainID
	}
	if to := tx.To(); to != nil && *to == types.EvidenceAddress && tx.Value().Sign() != 0 {
		return errors.New("evidence must not carry value")
	}
	if tx.Gas() < TxIntrinsicGas(tx.Data(), tx.To()) {
		return ErrIntrinsicGas
	}
	if tx.GasPrice().Cmp(cfg.MinGasPrice) < 0 {
		return ErrGasPriceTooLow
	}
	return nil
}

// BlockContext carries the consensus context a block executes in.
type BlockContext struct {
	Cfg       *Config
	Valset    *ValidatorSet           // validator set of the block's epoch
	Epoch     uint64                  // the block's epoch
	Pending   []types.ValidatorChange // changes accepted earlier in this epoch (appended to)
	EVMConfig *params.ChainConfig
	GetHash   func(uint64) common.Hash // for the BLOCKHASH opcode
	TxIndex   int                      // index of the transaction being applied

	ValsetOfEpoch func(uint64) (*ValidatorSet, error) // validator set of any known epoch
}

// ApplyTransaction executes one transaction against statedb. On error the
// state is left untouched and the transaction must not be included. A
// transaction whose EVM execution reverts IS valid: it is included with
// status 0 and pays for its gas, as on Ethereum.
func ApplyTransaction(ctx *BlockContext, db *state.StateDB, header *types.Header, tx *types.Transaction, cumGas *uint64) (*types.Receipt, error) {
	cfg := ctx.Cfg
	if err := ValidateTxStateless(cfg, tx); err != nil {
		return nil, err
	}
	var change *types.ValidatorChange
	var evidence interface{} // *types.DoubleSignEvidence or *types.DoubleProposalEvidence
	if to := tx.To(); to != nil && *to == types.ValidatorSysAddress {
		change = new(types.ValidatorChange)
		if err := rlp.DecodeBytes(tx.Data(), change); err != nil {
			return nil, fmt.Errorf("bad validator change payload: %w", err)
		}
		if err := ctx.Valset.VerifyChange(cfg.ChainID, ctx.Epoch, change, ctx.Pending); err != nil {
			return nil, err
		}
		// Adding a validator deposits its bond with the change; removals carry no value.
		bond := cfg.Rewards.ValidatorBond
		switch {
		case change.Op == types.ValsetAdd && tx.Value().Cmp(bond) < 0:
			return nil, fmt.Errorf("validator add must deposit a bond of at least %s wei", bond)
		case change.Op == types.ValsetRemove && tx.Value().Sign() != 0:
			return nil, errors.New("validator removal must not carry value")
		}
	} else if to != nil && *to == types.EvidenceAddress {
		ev, err := types.DecodeEvidence(tx.Data())
		if err != nil {
			return nil, fmt.Errorf("bad evidence payload: %w", err)
		}
		evidence = ev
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
	snap := db.Snapshot()
	receipt := &types.Receipt{TxHash: tx.Hash(), From: from, To: tx.To(), Status: types.ReceiptStatusSuccessful}
	var gasUsed uint64

	if change != nil || evidence != nil {
		// System transaction: no EVM, fixed intrinsic cost.
		if evidence != nil {
			if err := applyEvidence(ctx, db, header, evidence, from); err != nil {
				db.RevertToSnapshot(snap)
				return nil, err
			}
		}
		gasUsed = TxIntrinsicGas(tx.Data(), tx.To())
		fee := new(uint256.Int).Mul(price, uint256.NewInt(gasUsed))
		db.SubBalance(from, fee, tracing.BalanceDecreaseGasBuy)
		db.AddBalance(types.FeePoolAddress, fee, tracing.BalanceIncreaseRewardTransactionFee)
		db.SetNonce(from, nonce+1, tracing.NonceChangeEoACall)
		if change != nil && value.Sign() > 0 {
			db.SubBalance(from, value, tracing.BalanceChangeTransfer)
			db.AddBalance(types.BondAddress, value, tracing.BalanceChangeTransfer)
			addBond(db, change.Validator.Address, value.ToBig())
		}
		if change != nil && change.Op == types.ValsetRemove {
			scheduleBondRelease(ctx, db, change.Validator.Address)
		}
	} else {
		// SLH-DSA surcharge, then the standard Ethereum state transition with
		// the remaining gas. Base fee is zero, so all fees go to the proposer.
		sur := new(uint256.Int).Mul(price, uint256.NewInt(SigVerifyGas))
		db.SubBalance(from, sur, tracing.BalanceDecreaseGasBuy)
		db.AddBalance(types.FeePoolAddress, sur, tracing.BalanceIncreaseRewardTransactionFee)

		msg := &gcore.Message{
			To: tx.To(), From: from, Nonce: tx.Nonce(), Value: value, Data: tx.Data(),
			GasLimit: tx.Gas() - SigVerifyGas, GasPrice: price, GasFeeCap: price, GasTipCap: price,
		}
		db.SetTxContext(tx.Hash(), ctx.TxIndex, 0)
		evm := newEVM(ctx, db, header)
		evm.SetTxContext(gcore.NewEVMTxContext(msg))
		res, err := gcore.ApplyMessage(evm, msg, gcore.NewGasPool(header.GasLimit-*cumGas))
		if err != nil {
			db.RevertToSnapshot(snap)
			return nil, err
		}
		gasUsed = res.UsedGas + SigVerifyGas
		if res.Failed() {
			receipt.Status = types.ReceiptStatusFailed
		}
		receipt.Logs = db.GetLogs(tx.Hash(), header.Number, common.Hash{}, header.Time)
		if tx.To() == nil {
			receipt.ContractAddress = crypto.CreateAddress(from, tx.Nonce())
		}
	}
	db.Finalise(Rules)
	if change != nil {
		ctx.Pending = append(ctx.Pending, *change)
	}
	*cumGas += gasUsed
	receipt.GasUsed = gasUsed
	receipt.CumulativeGasUsed = *cumGas
	return receipt, nil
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
	feesBefore := db.GetBalance(types.FeePoolAddress).ToBig()
	for i, tx := range block.Transactions() {
		if seen[tx.Hash()] {
			return nil, 0, fmt.Errorf("duplicate tx %s", tx.Hash())
		}
		seen[tx.Hash()] = true
		ctx.TxIndex = i
		r, err := ApplyTransaction(ctx, db, header, tx, &cumGas)
		if err != nil {
			return nil, 0, fmt.Errorf("tx %d (%s): %w", i, tx.Hash(), err)
		}
		receipts = append(receipts, r)
	}
	if err := finalizeBlock(ctx, db, header, feesBefore); err != nil {
		return nil, 0, err
	}
	db.Finalise(Rules)
	return receipts, cumGas, nil
}
