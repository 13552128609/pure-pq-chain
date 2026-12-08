package core

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// ---------------------------------------------------------------- validator sets

func (bc *BlockChain) putValset(w ethdb.KeyValueWriter, epoch uint64, vs *ValidatorSet) {
	enc, _ := rlp.EncodeToBytes(vs.Validators)
	w.Put(u64Key(prefValset, epoch), enc)
	bc.vsMu.Lock()
	bc.valsets[epoch] = vs
	bc.vsMu.Unlock()
}

// ValidatorSetForEpoch returns the set of epoch e, if known.
func (bc *BlockChain) ValidatorSetForEpoch(e uint64) (*ValidatorSet, error) {
	bc.vsMu.Lock()
	defer bc.vsMu.Unlock()
	if vs, ok := bc.valsets[e]; ok {
		return vs, nil
	}
	data, err := bc.db.Get(u64Key(prefValset, e))
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("validator set for epoch %d not known yet", e)
	}
	var recs []types.ValidatorRecord
	if err := rlp.DecodeBytes(data, &recs); err != nil {
		return nil, err
	}
	vs, err := NewValidatorSet(recs)
	if err != nil {
		return nil, err
	}
	bc.valsets[e] = vs
	return vs, nil
}

// ValidatorSetAt returns the validator set that signs block h.
func (bc *BlockChain) ValidatorSetAt(h uint64) (*ValidatorSet, error) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.ValidatorSetForEpoch(bc.cfg.EpochOf(h))
}

// CurrentValidators returns the set that signs the next block.
func (bc *BlockChain) CurrentValidators() *ValidatorSet {
	vs, _ := bc.ValidatorSetAt(bc.CurrentBlock().Number() + 1)
	return vs
}

// PendingValidatorChanges returns changes accepted in the current epoch.
func (bc *BlockChain) PendingValidatorChanges() []types.ValidatorChange {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return append([]types.ValidatorChange(nil), bc.pending...)
}

func (bc *BlockChain) loadPending() error {
	next := bc.head.Number() + 1
	if bc.cfg.IsEpochEnd(bc.head.Number()) || bc.head.Number() == 0 {
		bc.pending = nil
		return nil
	}
	data, err := bc.db.Get(u64Key(prefPending, bc.cfg.EpochOf(next)))
	if err != nil || len(data) == 0 {
		bc.pending = nil
		return nil
	}
	return rlp.DecodeBytes(data, &bc.pending)
}

// blockContext builds the execution context for block number n on top of
// the head (must hold bc.mu).
func (bc *BlockChain) blockContext(n uint64) (*BlockContext, error) {
	epoch := bc.cfg.EpochOf(n)
	vs, err := bc.ValidatorSetForEpoch(epoch)
	if err != nil {
		return nil, err
	}
	var pending []types.ValidatorChange
	if bc.cfg.EpochOf(bc.head.Number()) == epoch && bc.head.Number() != 0 {
		pending = append(pending, bc.pending...)
	}
	return &BlockContext{Cfg: bc.cfg, Valset: vs, Epoch: epoch, Pending: pending,
		EVMConfig: bc.evmConfig, GetHash: bc.getHashFn(n), ValsetOfEpoch: bc.ValidatorSetForEpoch}, nil
}

// getHashFn serves BLOCKHASH for the 256 most recent ancestors of block n.
func (bc *BlockChain) getHashFn(n uint64) func(uint64) common.Hash {
	return func(k uint64) common.Hash {
		if k >= n || n-k > 256 {
			return common.Hash{}
		}
		if b := bc.GetBlockByNumber(k); b != nil {
			return b.Hash()
		}
		return common.Hash{}
	}
}

// ---------------------------------------------------------------- certificates

// GetCommitCert returns the stored certificate of block n (nil if pruned).
func (bc *BlockChain) GetCommitCert(n uint64) *types.CommitCert {
	data, err := bc.db.Get(u64Key(prefCert, n))
	if err != nil || len(data) == 0 {
		return nil
	}
	c := new(types.CommitCert)
	if rlp.DecodeBytes(data, c) != nil {
		return nil
	}
	return c
}

// ---------------------------------------------------------------- validation

// VerifyHeader checks b against its parent and the epoch's validator set.
// verifyHeader checks b against its parent and the epoch's validator set.
// requireSeal is true for proposals (before any vote). Committed blocks are
// authenticated by a commit certificate (directly or through the parent-hash
// chain to one), and are stored without the 17 KB proposer seal, so their
// seal is checked only when present.
func (bc *BlockChain) verifyHeader(b *types.Block, parent *types.Block, vs *ValidatorSet, requireSeal bool) error {
	h := b.Header()
	if h.ParentHash != parent.Hash() || h.Number != parent.Number()+1 {
		return fmt.Errorf("block %d does not extend head %d", h.Number, parent.Number())
	}
	if h.Time < parent.Time()+bc.cfg.BlockPeriod {
		return fmt.Errorf("block time %d too early (parent %d, period %d)", h.Time, parent.Time(), bc.cfg.BlockPeriod)
	}
	if h.ValidatorsHash != vs.Hash() {
		return errors.New("validators hash mismatch")
	}
	if h.GasLimit != parent.Header().GasLimit {
		return errors.New("gas limit change not allowed")
	}
	if h.GasUsed > h.GasLimit {
		return errors.New("gas used exceeds gas limit")
	}
	// ParentSigners: a bitmap over the parent's validator set with at least a
	// quorum of bits (the parent was committed by that many precommits).
	if h.Number == 1 {
		if len(h.ParentSigners) != 0 {
			return errors.New("block 1 must have no parent signers")
		}
	} else {
		ps, err := bc.ValidatorSetForEpoch(bc.cfg.EpochOf(h.Number - 1))
		if err != nil {
			return err
		}
		if len(h.ParentSigners) != (ps.Size()+7)/8 {
			return errors.New("parent signer bitmap has wrong length")
		}
		for i := ps.Size(); i < len(h.ParentSigners)*8; i++ {
			if types.BitSet(h.ParentSigners, i) {
				return errors.New("parent signer bitmap has bits beyond the validator set")
			}
		}
		if types.PopCount(h.ParentSigners) < ps.Quorum() {
			return errors.New("parent signer bitmap below quorum")
		}
		// A proposal must prove the bitmap with the parent's certificate.
		if requireSeal {
			lc := b.LastCommit()
			if lc == nil {
				return errors.New("proposal lacks the parent's commit certificate")
			}
			if err := ps.VerifyCommit(bc.cfg.ChainID, h.Number-1, h.ParentHash, lc); err != nil {
				return fmt.Errorf("proposal's parent certificate: %w", err)
			}
			if string(types.SignerBitmap(lc, ps.Size())) != string(h.ParentSigners) {
				return errors.New("parent signer bitmap does not match the parent certificate")
			}
		}
	}
	if err := bc.verifyLateSigners(b, requireSeal); err != nil {
		return err
	}
	if len(h.Extra) > 32 {
		return errors.New("extra data too long")
	}
	// The limit covers what is stored (header + transactions); the seal and
	// the parent certificate a proposal carries are transport-only.
	if b.Stripped().Size() > MaxBlockSize {
		return errors.New("block too large")
	}
	if types.DeriveRoot(b.Transactions()) != h.TxRoot {
		return errors.New("tx root mismatch")
	}
	// The builder must be a validator and seal with its registered key.
	rec, ok := vs.Get(h.Proposer)
	if !ok {
		return fmt.Errorf("block builder %s is not a validator", h.Proposer)
	}
	s := b.Seal()
	if !requireSeal && len(s.Sig) == 0 {
		return nil // seal pruned after commit; the certificate vouches for the block
	}
	if rec.Alg != s.Alg || string(rec.PubKey) != string(s.PubKey) {
		return errors.New("seal key is not the registered validator key")
	}
	return b.VerifySeal()
}

// execute runs b on the parent state and checks all post-state commitments.
// executeHook, if set (tests), runs at the start of every block execution.
var executeHook func()

func (bc *BlockChain) execute(b *types.Block, parent *types.Block, ctx *BlockContext) (*state.StateDB, types.Receipts, error) {
	if executeHook != nil {
		executeHook()
	}
	sdb, err := bc.StateAt(parent.StateRoot())
	if err != nil {
		return nil, nil, err
	}
	receipts, gasUsed, err := ProcessBlock(ctx, sdb, b)
	if err != nil {
		return nil, nil, err
	}
	h := b.Header()
	if gasUsed != h.GasUsed {
		return nil, nil, fmt.Errorf("gas used mismatch: header %d, computed %d", h.GasUsed, gasUsed)
	}
	if r := types.DeriveRoot(receipts); r != h.ReceiptRoot {
		return nil, nil, errors.New("receipt root mismatch")
	}
	if root := sdb.IntermediateRoot(Rules); root != h.StateRoot {
		return nil, nil, fmt.Errorf("state root mismatch: header %s, computed %s", h.StateRoot, root)
	}
	return sdb, receipts, nil
}

// ValidateProposal fully checks a proposed block extending the head (header,
// seal, transactions, state root) without writing anything. Validators run
// it before prevoting.
func (bc *BlockChain) ValidateProposal(b *types.Block) error {
	if b.Time() > uint64(time.Now().Unix())+MaxFutureDrift {
		return fmt.Errorf("block time %d too far in the future", b.Time())
	}
	// Header, seal, parent certificate and late-signature proofs are checked
	// before any transaction signature (prepare's verifyHeader): a Byzantine
	// proposer must not get every validator to verify ~500 garbage
	// signatures for a proposal whose seal is invalid anyway.
	p, err := bc.prepare(b, true, true)
	if err != nil {
		return err
	}
	bc.rememberPrepared(b.Hash(), p) // the commit of this block reuses it
	return nil
}

// ------------------------------------------------- execution outside the lock
//
// A block is executed against a snapshot of the head WITHOUT holding the
// chain lock (prepare); only writing the result takes the write lock
// (commitLocked), after checking that the head is still the block's parent.
// RPC reads, block building and proposal validation therefore never wait for
// a block's EVM execution, and a sync run releases the lock between blocks.

// prepared is a block executed on top of parent, ready to be committed.
type prepared struct {
	parent   *types.Block
	ctx      *BlockContext
	sdb      *state.StateDB
	receipts types.Receipts
}

// prepare checks b's header against the current head and executes it. With
// preverify, the transactions' signatures are checked in parallel after the
// header (and, for a proposal, the seal) passed. It holds bc.life for
// reading, so Close waits for it instead of closing the database under it.
func (bc *BlockChain) prepare(b *types.Block, requireSeal, preverify bool) (*prepared, error) {
	bc.life.RLock()
	defer bc.life.RUnlock()
	bc.mu.RLock()
	if bc.closed {
		bc.mu.RUnlock()
		return nil, ErrChainClosed
	}
	parent := bc.head
	known := bc.knownLocked(b)
	ctx, err := bc.blockContext(parent.Number() + 1)
	bc.mu.RUnlock()
	if known {
		return nil, ErrKnownBlock
	}
	if err != nil {
		return nil, err
	}
	if err := bc.verifyHeader(b, parent, ctx.Valset, requireSeal); err != nil {
		return nil, err
	}
	if preverify && !bc.preverifyTxs(b) {
		return nil, types.ErrInvalidSig
	}
	sdb, receipts, err := bc.execute(b, parent, ctx)
	if err != nil {
		return nil, err
	}
	return &prepared{parent: parent, ctx: ctx, sdb: sdb, receipts: receipts}, nil
}

// maxPrepared bounds the executed-but-uncommitted proposals kept for reuse.
const maxPrepared = 8

// rememberPrepared keeps the execution of a validated proposal so that
// committing the block does not execute it again.
func (bc *BlockChain) rememberPrepared(h common.Hash, p *prepared) {
	bc.prepMu.Lock()
	defer bc.prepMu.Unlock()
	if bc.prepared == nil {
		bc.prepared = map[common.Hash]*prepared{}
	}
	if _, ok := bc.prepared[h]; !ok {
		bc.prepOrder = append(bc.prepOrder, h)
	}
	bc.prepared[h] = p
	for len(bc.prepOrder) > maxPrepared {
		delete(bc.prepared, bc.prepOrder[0])
		bc.prepOrder = bc.prepOrder[1:]
	}
}

// takePrepared returns (and forgets) the kept execution of block h, if it
// was made on top of parent.
func (bc *BlockChain) takePrepared(h common.Hash, parent *types.Block) *prepared {
	bc.prepMu.Lock()
	defer bc.prepMu.Unlock()
	p := bc.prepared[h]
	if p == nil {
		return nil
	}
	delete(bc.prepared, h)
	for i, x := range bc.prepOrder {
		if x == h {
			bc.prepOrder = append(bc.prepOrder[:i], bc.prepOrder[i+1:]...)
			break
		}
	}
	if p.parent != parent {
		return nil
	}
	return p
}

// ErrHeadMoved: the head changed while a block was being executed (another
// path imported blocks meanwhile) and retrying did not settle it. It says
// nothing about the block itself: callers retry later and must not blame
// the peer that sent it.
var ErrHeadMoved = errors.New("head moved during execution")

// insertPrepared executes b (or reuses its validated execution) outside the
// lock and commits it. It retries if another insertion moved the head in
// between; a block that became known meanwhile returns ErrKnownBlock.
func (bc *BlockChain) insertPrepared(b *types.Block, cert *types.CommitCert) error {
	for attempt := 0; attempt < 3; attempt++ {
		head := bc.CurrentBlock()
		p := bc.takePrepared(b.Hash(), head)
		if p == nil {
			var err error
			if p, err = bc.prepare(b, false, false); err != nil {
				return err
			}
		}
		bc.mu.Lock()
		err := bc.commitLocked(b, cert, p)
		bc.mu.Unlock()
		if !errors.Is(err, ErrHeadMoved) {
			return err
		}
	}
	return ErrHeadMoved
}

// ---------------------------------------------------------------- insertion

// verifyLateSigners checks the header's LateSigners: entries for distinct,
// increasing ancestors within LateCommitWindow of the parent and in the
// block's epoch, well-formed non-empty bitmaps, at most MaxLateSigsPerBlock
// bits in all. A proposal (requireSeal) must also carry a valid precommit
// for every credited bit. (That the bits were not credited before is
// checked against state when the block executes.)
func (bc *BlockChain) verifyLateSigners(b *types.Block, requireSeal bool) error {
	h := b.Header()
	if len(h.LateSigners) == 0 {
		if len(b.LateCommits()) != 0 {
			return errors.New("late commits without late signers")
		}
		return nil
	}
	epoch := bc.cfg.EpochOf(h.Number)
	vs, err := bc.ValidatorSetForEpoch(epoch)
	if err != nil {
		return err
	}
	n := vs.Size()
	total := 0
	var prev uint64
	for _, l := range h.LateSigners {
		if l.Height < 1 || l.Height+2 > h.Number || l.Height+1+LateCommitWindow < h.Number {
			return fmt.Errorf("late signers for block %d outside the window", l.Height)
		}
		if bc.cfg.EpochOf(l.Height) != epoch {
			return errors.New("late signers from another epoch")
		}
		if l.Height <= prev {
			return errors.New("late signers not in increasing height order")
		}
		prev = l.Height
		if len(l.Signers) != (n+7)/8 {
			return errors.New("late signer bitmap has wrong length")
		}
		for i := n; i < len(l.Signers)*8; i++ {
			if types.BitSet(l.Signers, i) {
				return errors.New("late signer bitmap has bits beyond the validator set")
			}
		}
		c := types.PopCount(l.Signers)
		if c == 0 {
			return errors.New("empty late signer bitmap")
		}
		total += c
	}
	if total > MaxLateSigsPerBlock {
		return fmt.Errorf("more than %d late signatures", MaxLateSigsPerBlock)
	}
	if !requireSeal {
		return nil // committed block: its certificate vouches for it
	}
	proofs := b.LateCommits()
	if len(proofs) != len(h.LateSigners) {
		return errors.New("proposal lacks proofs for its late signers")
	}
	for i, l := range h.LateSigners {
		c := proofs[i]
		anc := bc.GetBlockByNumber(l.Height)
		if c == nil || anc == nil || c.Height != l.Height || c.BlockHash != anc.Hash() {
			return fmt.Errorf("late commit proof for block %d does not match the chain", l.Height)
		}
		if len(c.Sigs) != types.PopCount(l.Signers) || string(types.SignerBitmap(c, n)) != string(l.Signers) {
			return fmt.Errorf("late commit proof for block %d does not match its bitmap", l.Height)
		}
		for _, sig := range c.Sigs {
			v := &types.Vote{Type: types.Precommit, Height: l.Height, Round: c.Round, BlockHash: c.BlockHash,
				Validator: vs.Validators[sig.Index].Address, Sig: sig.Sig}
			if err := vs.VerifyVote(bc.cfg.ChainID, v); err != nil {
				return fmt.Errorf("late precommit for block %d: %w", l.Height, err)
			}
		}
	}
	return nil
}

// preverifyTxs checks the SLH-DSA signatures of the blocks' transactions in
// parallel and BEFORE the chain lock is taken. Verify caches a successful
// result in the transaction, so execution under the lock (which still checks
// every signature) finds them done: a full 4 MB block holds ~500 txs at
// ~1.4 ms each, which used to be ~0.75 s with the write lock held, per
// block. Failures are not cached and are reported by the normal execution.
// preverifyHook, if set (tests), is told how many signatures preverifyTxs checks.
var preverifyHook func(n int)

func (bc *BlockChain) preverifyTxs(blocks ...*types.Block) bool {
	var txs []*types.Transaction
	for _, b := range blocks {
		txs = append(txs, b.Transactions()...)
	}
	if len(txs) == 0 {
		return true
	}
	workers := min(runtime.NumCPU(), len(txs))
	var next, done atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Stop at the first invalid signature: the block is rejected
			// anyway, so checking the rest would only burn CPU.
			for !failed.Load() {
				i := int(next.Add(1) - 1)
				if i >= len(txs) {
					return
				}
				done.Add(1)
				if _, err := txs[i].Verify(bc.cfg.ChainID); err != nil {
					failed.Store(true)
				}
			}
		}()
	}
	wg.Wait()
	if preverifyHook != nil {
		preverifyHook(int(done.Load()))
	}
	return !failed.Load()
}

// InsertBlock validates b together with its commit certificate and makes
// it the new head.
//
// Order matters for DoS resistance: everything cheap (does b extend the
// head?) and the certificate (a few signatures) is checked first, under the
// read lock; only a block that 2/3 of the validators committed gets its
// transactions' signatures verified (up to ~500 per block), outside any
// lock; then the write lock is taken and the head re-checked.
func (bc *BlockChain) InsertBlock(b *types.Block, cert *types.CommitCert) error {
	bc.mu.RLock()
	_, err := bc.checkBlockLocked(b, cert)
	bc.mu.RUnlock()
	if err != nil {
		return err
	}
	bc.preverifyTxs(b)
	return bc.insertPrepared(b, cert)
}

// checkBlockLocked runs InsertBlock's checks short of executing b and
// returns the head they were made against. Callers hold bc.mu (read or write).
func (bc *BlockChain) checkBlockLocked(b *types.Block, cert *types.CommitCert) (*types.Block, error) {
	if bc.closed {
		return nil, ErrChainClosed
	}
	head := bc.head
	if bc.knownLocked(b) {
		return nil, ErrKnownBlock
	}
	if b.Number() != head.Number()+1 || b.ParentHash() != head.Hash() {
		return nil, fmt.Errorf("block %d does not extend the head %d", b.Number(), head.Number())
	}
	vs, err := bc.ValidatorSetForEpoch(bc.cfg.EpochOf(b.Number()))
	if err != nil {
		return nil, err
	}
	if err := vs.VerifyCommit(bc.cfg.ChainID, b.Number(), b.Hash(), cert); err != nil {
		return nil, err
	}
	return head, nil
}

// InsertChain imports a contiguous run of committed blocks whose LAST block
// carries a certificate; earlier blocks are authenticated through the
// parent-hash chain (their own certificates may have been pruned). The run
// must not cross an epoch boundary except at its very end. As in
// InsertBlock, the run's shape and its certificate are checked before any
// transaction signature.
func (bc *BlockChain) InsertChain(run []types.BlockAndCert) (int, error) {
	bc.mu.RLock()
	todo, certs, err := bc.checkRunLocked(run)
	bc.mu.RUnlock()
	if err != nil || len(todo) == 0 {
		return 0, err
	}
	blocks := make([]*types.Block, len(todo))
	for i, x := range todo {
		blocks[i] = x.Block
	}
	bc.preverifyTxs(blocks...)
	// One block at a time, each executed outside the lock: the write lock is
	// held only while a block's result is written, never for a whole run.
	for i, x := range todo {
		if err := bc.insertPrepared(x.Block, certs[i]); err != nil && !errors.Is(err, ErrKnownBlock) {
			return i, err
		}
	}
	return len(todo), nil
}

// checkRunLocked validates a sync run without executing it: it drops the
// blocks we already have and checks contiguity from the head, parent links,
// the epoch rule and the final certificate. It returns the blocks to insert
// and, for each, the certificate to store (nil for an absent or invalid
// intermediate one). Callers hold bc.mu (read or write).
func (bc *BlockChain) checkRunLocked(run []types.BlockAndCert) ([]types.BlockAndCert, []*types.CommitCert, error) {
	if bc.closed {
		return nil, nil, ErrChainClosed
	}
	for _, x := range run {
		if x.Block == nil {
			return nil, nil, errors.New("sync run contains an empty entry")
		}
	}
	// Skip blocks we already have.
	for len(run) > 0 && run[0].Block.Number() <= bc.head.Number() {
		if !bc.knownLocked(run[0].Block) {
			return nil, nil, errors.New("sync run conflicts with local chain")
		}
		run = run[1:]
	}
	if len(run) == 0 {
		return nil, nil, nil
	}
	last := run[len(run)-1]
	if last.Cert == nil {
		return nil, nil, errors.New("sync run must end with a commit certificate")
	}
	epoch := bc.cfg.EpochOf(run[0].Block.Number())
	if bc.cfg.EpochOf(last.Block.Number()) != epoch {
		return nil, nil, errors.New("sync run crosses an epoch boundary")
	}
	parent := bc.head.Hash()
	for i, x := range run {
		if x.Block.Number() != bc.head.Number()+1+uint64(i) {
			return nil, nil, errors.New("sync run is not contiguous")
		}
		if x.Block.ParentHash() != parent {
			return nil, nil, errors.New("sync run has a broken parent link")
		}
		parent = x.Block.Hash()
	}
	vs, err := bc.ValidatorSetForEpoch(epoch)
	if err != nil {
		return nil, nil, err
	}
	if err := vs.VerifyCommit(bc.cfg.ChainID, last.Block.Number(), last.Block.Hash(), last.Cert); err != nil {
		return nil, nil, err
	}
	certs := make([]*types.CommitCert, len(run))
	for i, x := range run {
		certs[i] = x.Cert
		if x.Cert != nil && i != len(run)-1 && vs.VerifyCommit(bc.cfg.ChainID, x.Block.Number(), x.Block.Hash(), x.Cert) != nil {
			certs[i] = nil // do not store an invalid intermediate certificate
		}
	}
	return run, certs, nil
}

func (bc *BlockChain) knownLocked(b *types.Block) bool {
	if b.Number() > bc.head.Number() {
		return false
	}
	known := bc.GetBlockByNumber(b.Number())
	return known != nil && known.Hash() == b.Hash()
}

// commitLocked writes a block executed by prepare and makes it the head.
// cert may be nil only when b is authenticated by a later certificate
// (InsertChain, InsertSynced). The caller holds the write lock; ErrHeadMoved
// means p was executed on a head that is no longer current.
func (bc *BlockChain) commitLocked(b *types.Block, cert *types.CommitCert, p *prepared) error {
	if bc.closed {
		return ErrChainClosed
	}
	if bc.knownLocked(b) {
		return ErrKnownBlock
	}
	if bc.head != p.parent {
		return ErrHeadMoved
	}
	ctx, sdb, receipts := p.ctx, p.sdb, p.receipts
	root, err := sdb.Commit(Rules, b.Number())
	if err != nil {
		return err
	}
	if err := bc.tdb.Commit(root, false); err != nil {
		return err
	}

	batch := bc.db.NewBatch()
	n := b.Number()
	epoch := ctx.Epoch
	// Validator set bookkeeping.
	if bc.cfg.IsEpochEnd(n) {
		next, err := ctx.Valset.Apply(ctx.Pending)
		if err != nil {
			return fmt.Errorf("applying validator changes: %w", err)
		}
		bc.putValset(batch, epoch+1, next)
		batch.Delete(u64Key(prefPending, epoch))
	} else if len(ctx.Pending) > 0 {
		enc, _ := rlp.EncodeToBytes(ctx.Pending)
		batch.Put(u64Key(prefPending, epoch), enc)
	}
	// Certificate bookkeeping: keep anchors and the newest LateCommitWindow+1
	// certificates (later proposers credit late precommits from them); prune
	// the one that falls out of that window.
	if cert != nil {
		enc, _ := rlp.EncodeToBytes(cert)
		batch.Put(u64Key(prefCert, n), enc)
	}
	if n > LateCommitWindow+1 {
		if p := n - LateCommitWindow - 1; !bc.cfg.IsAnchor(p) {
			batch.Delete(u64Key(prefCert, p))
		}
	}
	if err := bc.writeBlock(batch, b, receipts, nil); err != nil {
		return err
	}
	pruned := bc.expireHistory(batch, n)
	if err := batch.Write(); err != nil {
		return err
	}
	bc.pruned.Store(pruned)
	bc.setHead(b)
	if bc.cfg.IsEpochEnd(n) {
		bc.pending = nil
	} else {
		bc.pending = ctx.Pending
	}
	bc.notify(b)
	return nil
}

func (bc *BlockChain) writeBlock(batch ethdb.Batch, b *types.Block, receipts types.Receipts, _ *types.CommitCert) error {
	// Store without the proposer seal: ~17 KB per block (128f) that the commit
	// certificate makes redundant once the block is committed.
	enc, err := rlp.EncodeToBytes(b.Stripped())
	if err != nil {
		return err
	}
	h := b.Hash()
	batch.Put(hashKey(prefBlock, h), enc)
	batch.Put(numKey(b.Number()), h[:])
	rs := receipts
	if rs == nil {
		rs = types.Receipts{}
	}
	renc, err := rlp.EncodeToBytes(rs)
	if err != nil {
		return err
	}
	batch.Put(hashKey(prefReceipt, h), renc)
	for i, tx := range b.Transactions() {
		loc, _ := rlp.EncodeToBytes(&txLoc{Block: h, Index: uint64(i)})
		batch.Put(hashKey(prefTxLoc, tx.Hash()), loc)
	}
	batch.Put(keyHead, h[:])
	if bc.head == nil { // genesis: no later write in this call
		return batch.Write()
	}
	return nil
}

// SyncRange returns committed blocks starting at from, up to the next anchor
// (whose certificate is kept) or the head, limited to maxBytes. A receiver
// buffers runs until one ends with a certificate, then calls InsertChain.
func (bc *BlockChain) SyncRange(from uint64, maxBytes uint64) []types.BlockAndCert {
	head := bc.CurrentBlock().Number()
	if from == 0 || from > head {
		return nil
	}
	end := bc.cfg.NextAnchor(from)
	if end > head {
		end = head
	}
	var (
		out  []types.BlockAndCert
		size uint64
	)
	for n := from; n <= end; n++ {
		b := bc.GetBlockByNumber(n)
		if b == nil {
			break
		}
		c := bc.GetCommitCert(n)
		sz := b.Size()
		if c != nil {
			sz += uint64(c.Size())
		}
		if len(out) > 0 && size+sz > maxBytes {
			break
		}
		size += sz
		out = append(out, types.BlockAndCert{Block: b, Cert: c})
	}
	return out
}

// MinHistoryRetention is the smallest allowed --history-retention: BLOCKHASH
// needs the 256 latest ancestors, plus headroom for peers syncing near the head.
var MinHistoryRetention uint64 = 1024

// SetHistoryRetention makes the node keep only the newest n block bodies,
// receipts, tx lookups and certificates (0 = archive node, keep everything).
// The number->hash index, validator sets and genesis are always kept.
func (bc *BlockChain) SetHistoryRetention(n uint64) error {
	if n != 0 && n < MinHistoryRetention {
		return fmt.Errorf("history retention must be 0 (archive) or >= %d blocks", MinHistoryRetention)
	}
	bc.mu.Lock()
	bc.retention = n
	bc.mu.Unlock()
	return nil
}

// HistoryRetention returns the configured retention (0 = archive).
func (bc *BlockChain) HistoryRetention() uint64 { return bc.retention }

// maxExpirePerInsert bounds how many old blocks one insert deletes. Normally
// one block expires per insert; after the retention shrank (or an archive
// node switched to pruned mode) the backlog is worked off at this rate
// instead of in one long pause.
const maxExpirePerInsert = 64

// expireHistory deletes, in batch, the history of blocks pruned+1 ..
// head-retention (at most maxExpirePerInsert of them) and returns the new
// pruned watermark, which the caller publishes after the batch is written.
func (bc *BlockChain) expireHistory(batch ethdb.Batch, head uint64) uint64 {
	pruned := bc.pruned.Load()
	if bc.retention == 0 || head <= bc.retention {
		return pruned
	}
	target := head - bc.retention // genesis (0) is never deleted: target >= 1 here
	if target > pruned+maxExpirePerInsert {
		target = pruned + maxExpirePerInsert
	}
	for n := pruned + 1; n <= target; n++ {
		if b := bc.GetBlockByNumber(n); b != nil {
			h := b.Hash()
			for _, tx := range b.Transactions() {
				batch.Delete(hashKey(prefTxLoc, tx.Hash()))
			}
			batch.Delete(hashKey(prefBlock, h))
			batch.Delete(hashKey(prefReceipt, h))
		}
		batch.Delete(u64Key(prefCert, n))
	}
	if target > pruned {
		batch.Put(keyPruned, binary.BigEndian.AppendUint64(nil, target))
		return target
	}
	return pruned
}

// OldestAvailable returns the lowest block number whose body is still stored
// (0 when nothing was deleted). It reflects what is actually on disk.
func (bc *BlockChain) OldestAvailable() uint64 {
	if p := bc.pruned.Load(); p > 0 {
		return p + 1
	}
	return 0
}

// HistoryPrunedError reports a request for history this node deleted. It
// carries the JSON-RPC code 4444 used by Ethereum clients for pruned history.
type HistoryPrunedError struct{ Oldest uint64 }

func (e *HistoryPrunedError) Error() string {
	return fmt.Sprintf("history pruned: this node keeps blocks from %d on (use an archive node)", e.Oldest)
}
func (e *HistoryPrunedError) ErrorCode() int { return 4444 }

// CheckAvailable returns a *HistoryPrunedError if block n was deleted.
func (bc *BlockChain) CheckAvailable(n uint64) error {
	if p := bc.pruned.Load(); n >= 1 && n <= p {
		return &HistoryPrunedError{Oldest: p + 1}
	}
	return nil
}

// AddLateCommitSig adds a valid precommit that arrived after its block was
// committed to that block's stored certificate, for the head and the
// LateCommitWindow blocks before it. The head's certificate is what the next
// proposal carries as LastCommit (ParentSigners); older ones feed the
// LateSigners of later proposals. The vote must be for the committed hash in
// the certificate's round.
func (bc *BlockChain) AddLateCommitSig(v *types.Vote) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.closed {
		return ErrChainClosed
	}
	head := bc.head
	if v.Type != types.Precommit || v.Height > head.Number() || v.Height+LateCommitWindow < head.Number() {
		return errors.New("not a precommit for a recent block")
	}
	blk := head
	if v.Height != head.Number() {
		blk = bc.GetBlockByNumber(v.Height)
	}
	if blk == nil || v.BlockHash != blk.Hash() {
		return errors.New("precommit is not for the committed block")
	}
	cert := bc.GetCommitCert(v.Height)
	if cert == nil || cert.Round != v.Round {
		return errors.New("precommit is for another round than the certificate")
	}
	vs, err := bc.ValidatorSetForEpoch(bc.cfg.EpochOf(v.Height))
	if err != nil {
		return err
	}
	idx := vs.Index(v.Validator)
	if idx < 0 {
		return errors.New("not a validator")
	}
	for _, s := range cert.Sigs {
		if int(s.Index) == idx {
			return errors.New("already in certificate")
		}
	}
	if err := vs.VerifyVote(bc.cfg.ChainID, v); err != nil {
		return err
	}
	cert.Sigs = append(cert.Sigs, types.CommitSig{Index: uint32(idx), Sig: v.Sig})
	sort.Slice(cert.Sigs, func(i, j int) bool { return cert.Sigs[i].Index < cert.Sigs[j].Index })
	enc, _ := rlp.EncodeToBytes(cert)
	return bc.db.Put(u64Key(prefCert, v.Height), enc)
}
