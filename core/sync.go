package core

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Header-first sync.
//
// A syncing node first fetches the headers from its head up to the next
// anchor (a block whose commit certificate every node keeps: multiples of
// CertInterval, epoch ends) together with that certificate, and checks them
// with VerifySyncHeaders: headers are small (~300 B), linked by parent
// hashes, and the certificate proves the last one, so the whole run is
// authenticated before any block body is downloaded. Bodies are then fetched
// in small batches and each is imported as soon as it arrives
// (InsertSynced), after checking that it matches its authenticated header.
// Nothing unauthenticated is buffered, so a peer cannot make a syncing node
// hold hundreds of MB of fabricated blocks.

// MaxSyncHeaders bounds one header response (a range never exceeds the
// distance to the next anchor, which is at most CertInterval).
const MaxSyncHeaders = CertInterval

// GetHeaderByNumber returns the header of block n without decoding the
// block's transactions.
func (bc *BlockChain) GetHeaderByNumber(n uint64) *types.Header {
	h, err := bc.db.Get(numKey(n))
	if err != nil || len(h) == 0 {
		return nil
	}
	data, err := bc.db.Get(hashKey(prefBlock, common.BytesToHash(h)))
	if err != nil || len(data) == 0 {
		return nil
	}
	s := rlp.NewStream(bytes.NewReader(data), uint64(len(data)))
	if _, err := s.List(); err != nil {
		return nil
	}
	hdr := new(types.Header)
	if err := s.Decode(hdr); err != nil {
		return nil
	}
	return hdr
}

// SyncHeaders serves a header request: the headers of blocks from .. end,
// where end is the next anchor at or after from (or the head, if nearer),
// and the commit certificate of end. It returns nil if from is not served
// (beyond the head, or history this node pruned).
func (bc *BlockChain) SyncHeaders(from uint64) ([]*types.Header, *types.CommitCert) {
	head := bc.CurrentBlock().Number()
	if from == 0 || from > head {
		return nil, nil
	}
	end := bc.cfg.NextAnchor(from)
	if end > head {
		end = head
	}
	cert := bc.GetCommitCert(end)
	if cert == nil {
		return nil, nil
	}
	out := make([]*types.Header, 0, end-from+1)
	for n := from; n <= end; n++ {
		h := bc.GetHeaderByNumber(n)
		if h == nil {
			return nil, nil
		}
		out = append(out, h)
	}
	return out, cert
}

// SyncTarget is a run of headers following the local head, authenticated by
// the commit certificate of its last header.
type SyncTarget struct {
	from   uint64
	hashes []common.Hash
	roots  []common.Hash // transaction roots, to check bodies cheaply
	cert   *types.CommitCert
}

// From and To are the first and last block numbers of the target.
func (t *SyncTarget) From() uint64 { return t.from }
func (t *SyncTarget) To() uint64   { return t.from + uint64(len(t.hashes)) - 1 }

// Hash returns the authenticated hash of block n, if n is in the target.
func (t *SyncTarget) Hash(n uint64) (common.Hash, bool) {
	if n < t.from || n > t.To() {
		return common.Hash{}, false
	}
	return t.hashes[n-t.from], true
}

// VerifySyncHeaders checks a header response against the local head: it must
// start right after the head, be linked by parent hashes, stay within one
// epoch (the last header may end it) and end with a header that cert
// commits. On success every header in it is authenticated.
func (bc *BlockChain) VerifySyncHeaders(headers []*types.Header, cert *types.CommitCert) (*SyncTarget, error) {
	if len(headers) == 0 {
		return nil, errors.New("no headers")
	}
	if len(headers) > MaxSyncHeaders {
		return nil, fmt.Errorf("%d headers, more than %d", len(headers), MaxSyncHeaders)
	}
	if cert == nil {
		return nil, errors.New("header run without a commit certificate")
	}
	bc.mu.RLock()
	head := bc.head
	bc.mu.RUnlock()
	first, last := headers[0], headers[len(headers)-1]
	if first.Number != head.Number()+1 || first.ParentHash != head.Hash() {
		return nil, fmt.Errorf("headers start at %d, not after the head %d", first.Number, head.Number())
	}
	epoch := bc.cfg.EpochOf(first.Number)
	if bc.cfg.EpochOf(last.Number) != epoch {
		return nil, errors.New("header run crosses an epoch boundary")
	}
	t := &SyncTarget{from: first.Number, cert: cert}
	parent := head.Hash()
	for i, h := range headers {
		if h == nil || h.Number != first.Number+uint64(i) || h.ParentHash != parent {
			return nil, errors.New("header run is not linked")
		}
		hash := h.Hash()
		t.hashes = append(t.hashes, hash)
		t.roots = append(t.roots, h.TxRoot)
		parent = hash
	}
	vs, err := bc.ValidatorSetForEpoch(epoch)
	if err != nil {
		return nil, err
	}
	if err := vs.VerifyCommit(bc.cfg.ChainID, last.Number, parent, cert); err != nil {
		return nil, fmt.Errorf("header run certificate: %w", err)
	}
	return t, nil
}

// InsertSynced imports block b of target t: b must be the next block after
// the head and match its authenticated header. Cheap body checks (hash,
// transaction root, size) come before the transactions' signatures are
// verified; the last block of the target stores the target's certificate.
func (bc *BlockChain) InsertSynced(t *SyncTarget, b *types.Block) error {
	want, ok := t.Hash(b.Number())
	if !ok || b.Hash() != want {
		return fmt.Errorf("block %d does not match its authenticated header", b.Number())
	}
	if types.DeriveRoot(b.Transactions()) != t.roots[b.Number()-t.from] {
		return fmt.Errorf("block %d: transactions do not match the header", b.Number())
	}
	if b.Stripped().Size() > MaxBlockSize {
		return errors.New("block too large")
	}
	bc.preverifyTxs(b) // authenticated: committed by 2/3 of the validators
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.closed {
		return ErrChainClosed
	}
	if bc.knownLocked(b) {
		return ErrKnownBlock
	}
	if b.Number() != bc.head.Number()+1 || b.ParentHash() != bc.head.Hash() {
		return fmt.Errorf("block %d does not extend the head %d", b.Number(), bc.head.Number())
	}
	var cert *types.CommitCert
	if b.Number() == t.To() {
		cert = t.cert
	}
	return bc.insertLocked(b, cert)
}
