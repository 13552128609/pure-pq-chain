package core

import (
	"errors"

	"github.com/ethereum/go-ethereum/core/state"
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
	bc.life.RLock() // Close waits for us (we execute outside bc.mu)
	defer bc.life.RUnlock()
	if bc.closed {
		return nil, ErrChainClosed
	}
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
	// Late precommits: credit signatures of recent ancestors that are in our
	// stored certificates but were not credited by the blocks so far (a
	// proposer left them out, or they arrived after the next block started).
	var lateProofs []*types.CommitCert
	header.LateSigners, lateProofs = bc.lateSigners(sdb, ctx, header.Number)
	feesBefore := sdb.GetBalance(types.FeePoolAddress).ToBig()
	var (
		included types.Transactions
		receipts types.Receipts
		cumGas   uint64
		size     uint64 = 1024 // header + seal headroom
		dropped         = map[*types.Transaction]error{}
	)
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
	block, err := types.SealBlock(types.NewBlock(header, included).WithLastCommit(lastCommit).WithLateCommits(lateProofs), key)
	if err != nil {
		return nil, err
	}
	return &BuildResult{Block: block, Dropped: dropped}, nil
}

// lateSigners picks, for block number num, uncredited precommits of the
// ancestors num-1-LateCommitWindow .. num-2 in the same epoch, from the
// stored certificates, up to MaxLateSigsPerBlock. sdb is the parent state.
func (bc *BlockChain) lateSigners(sdb *state.StateDB, ctx *BlockContext, num uint64) ([]types.LateSigners, []*types.CommitCert) {
	var late []types.LateSigners
	var proofs []*types.CommitCert
	epoch := bc.cfg.EpochOf(num)
	n := ctx.Valset.Size()
	budget := MaxLateSigsPerBlock
	lo := uint64(1)
	if num > LateCommitWindow+1 {
		lo = num - 1 - LateCommitWindow
	}
	for hh := lo; hh+2 <= num && budget > 0; hh++ {
		if bc.cfg.EpochOf(hh) != epoch {
			continue
		}
		cert := bc.GetCommitCert(hh)
		if cert == nil {
			continue
		}
		credited := getCredited(sdb, hh, n)
		bm := make([]byte, (n+7)/8)
		var sigs []types.CommitSig
		for _, sg := range cert.Sigs {
			i := int(sg.Index)
			if i >= n || types.BitSet(credited, i) || types.BitSet(bm, i) {
				continue
			}
			if budget == 0 {
				break
			}
			bm[i/8] |= 1 << (uint(i) % 8)
			sigs = append(sigs, sg)
			budget--
		}
		if len(sigs) > 0 {
			late = append(late, types.LateSigners{Height: hh, Signers: bm})
			proofs = append(proofs, &types.CommitCert{Height: hh, Round: cert.Round, BlockHash: cert.BlockHash, Sigs: sigs})
		}
	}
	return late, proofs
}
