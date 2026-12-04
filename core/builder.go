package core

import (
	"errors"

	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// BuildResult reports what happened to each candidate transaction.
type BuildResult struct {
	Block   *types.Block
	Dropped map[*types.Transaction]error // invalid txs the pool should evict
}

// BuildBlock executes candidate txs (already ordered by the pool) on top of
// the head, skipping invalid ones, and returns a block sealed by key. Which
// validator may propose in which round is decided by the consensus engine.
func (bc *BlockChain) BuildBlock(timestamp uint64, txs []*types.Transaction, key *pq.PrivateKey) (*BuildResult, error) {
	bc.mu.RLock()
	parent := bc.head
	ctx, err := bc.blockContext(parent.Number() + 1)
	bc.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !ctx.Valset.Contains(key.Address()) {
		return nil, errors.New("not a validator")
	}
	sdb, err := bc.StateAt(parent.StateRoot())
	if err != nil {
		return nil, err
	}
	header := &types.Header{
		ParentHash: parent.Hash(),
		Number:     parent.Number() + 1,
		Time:       timestamp,
		Proposer:   key.Address(),
		GasLimit:   parent.Header().GasLimit,

		ValidatorsHash: ctx.Valset.Hash(),
	}
	// Reward participation: who signed the parent's commit certificate.
	var lastCommit *types.CommitCert
	if parent.Number() > 0 {
		lastCommit = bc.GetCommitCert(parent.Number())
		ps, err := bc.ValidatorSetAt(parent.Number())
		if err != nil {
			return nil, err
		}
		if lastCommit == nil {
			return nil, errors.New("no commit certificate for the head block")
		}
		header.ParentSigners = types.SignerBitmap(lastCommit, ps.Size())
	}
	feesBefore := sdb.GetBalance(types.FeePoolAddress).ToBig()
	var (
		included types.Transactions
		receipts types.Receipts
		cumGas   uint64
		size     uint64 = 1024 // header + seal headroom
		dropped         = map[*types.Transaction]error{}
	)
	size += uint64(key.Alg().SignatureSize() + key.Alg().PublicKeySize())
	for _, tx := range txs {
		if size+tx.Size() > MaxBlockSize {
			break
		}
		if cumGas+tx.Gas() > header.GasLimit {
			break
		}
		snap := sdb.Snapshot()
		ctx.TxIndex = len(included)
		r, err := ApplyTransaction(ctx, sdb, header, tx, &cumGas)
		if err != nil {
			sdb.RevertToSnapshot(snap)
			if !errors.Is(err, ErrNonceTooHigh) {
				dropped[tx] = err
			}
			continue
		}
		included = append(included, tx)
		receipts = append(receipts, r)
		size += tx.Size()
	}
	header.GasUsed = cumGas
	header.ReceiptRoot = types.DeriveRoot(receipts)
	if err := finalizeBlock(ctx, sdb, header, feesBefore); err != nil {
		return nil, err
	}
	header.StateRoot = sdb.IntermediateRoot(Rules)
	block, err := types.SealBlock(types.NewBlock(header, included).WithLastCommit(lastCommit), key)
	if err != nil {
		return nil, err
	}
	return &BuildResult{Block: block, Dropped: dropped}, nil
}
