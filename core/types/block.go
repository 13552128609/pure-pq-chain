package types

import (
	"bytes"
	"errors"
	"io"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// EmptyRoot is the root of an empty trie.
var EmptyRoot = gethtypes.EmptyRootHash

// Header is the consensus block header. The block hash covers every field
// here; the proposer's signature lives in Seal (outside the hash) so that in
// the BFT phase the same hash can be voted on and a commit certificate
// attached later without changing it.
type Header struct {
	ParentHash  common.Hash
	Number      uint64
	Time        uint64 // unix seconds
	Proposer    common.Address
	StateRoot   common.Hash
	TxRoot      common.Hash
	ReceiptRoot common.Hash
	GasLimit    uint64
	GasUsed     uint64
	// ValidatorsHash commits to the validator set of this block's epoch.
	ValidatorsHash common.Hash
	// ParentSigners is a bitmap over the parent's validator set: bit i is set
	// if validator i's precommit is in the parent's commit certificate. It
	// drives the participation-based reward split (M6).
	ParentSigners []byte
	Extra         []byte
	// LateSigners credits precommits for recent ancestors (up to
	// LateCommitWindow heights back, same epoch) that no earlier block
	// credited: a proposer that leaves signatures out of ParentSigners
	// cannot exclude a validator, because a later proposer adds them here.
	// Optional and last, so headers without it encode (and hash) as before.
	LateSigners []LateSigners `rlp:"optional"`
}

// LateSigners is a bitmap, over the validator set of Height, of precommits
// for block Height credited by this block.
type LateSigners struct {
	Height  uint64
	Signers []byte
}

// SignerBitmap builds the ParentSigners bitmap from a commit certificate.
func SignerBitmap(c *CommitCert, n int) []byte {
	bm := make([]byte, (n+7)/8)
	if c == nil {
		return bm
	}
	for _, s := range c.Sigs {
		if int(s.Index) < n {
			bm[s.Index/8] |= 1 << (s.Index % 8)
		}
	}
	return bm
}

// BitSet reports whether bit i of bm is set.
func BitSet(bm []byte, i int) bool { return i/8 < len(bm) && bm[i/8]&(1<<(uint(i)%8)) != 0 }

// PopCount counts set bits.
func PopCount(bm []byte) int {
	n := 0
	for _, b := range bm {
		for ; b != 0; b &= b - 1 {
			n++
		}
	}
	return n
}

func (h *Header) Hash() common.Hash { return rlpHash(h) }

// Seal is the proposer's SLH-DSA signature over the header hash.
type Seal struct {
	Alg    uint8
	PubKey []byte
	Sig    []byte
}

// Block is a header, its transactions and its seal.
type Block struct {
	header *Header
	txs    Transactions
	seal   Seal
	// lastCommit is the parent's commit certificate, carried by proposals so
	// validators can check ParentSigners; like the seal it is outside the
	// block hash and not stored once the block is committed.
	lastCommit *CommitCert
	// lateCommits prove the header's LateSigners: one partial certificate
	// per entry, holding exactly the credited precommits. Transport-only.
	lateCommits []*CommitCert

	hash atomic.Pointer[common.Hash]
	size atomic.Uint64
}

type extBlock struct {
	Header      *Header
	Txs         []*Transaction
	Seal        Seal
	LastCommit  *CommitCert   `rlp:"nil"`
	LateCommits []*CommitCert `rlp:"optional"`
}

// NewBlock assembles a block. TxRoot is (re)computed from txs.
func NewBlock(h *Header, txs []*Transaction) *Block {
	cp := *h
	cp.Extra = common.CopyBytes(h.Extra)
	cp.ParentSigners = common.CopyBytes(h.ParentSigners)
	cp.LateSigners = nil
	for _, l := range h.LateSigners {
		cp.LateSigners = append(cp.LateSigners, LateSigners{Height: l.Height, Signers: common.CopyBytes(l.Signers)})
	}
	cp.TxRoot = DeriveRoot(Transactions(txs))
	return &Block{header: &cp, txs: append(Transactions(nil), txs...)}
}

func (b *Block) Header() *Header            { cp := *b.header; return &cp }
func (b *Block) Transactions() Transactions { return b.txs }
func (b *Block) Seal() Seal                 { return b.seal }
func (b *Block) Number() uint64             { return b.header.Number }
func (b *Block) Time() uint64               { return b.header.Time }
func (b *Block) ParentHash() common.Hash    { return b.header.ParentHash }
func (b *Block) StateRoot() common.Hash     { return b.header.StateRoot }

func (b *Block) Hash() common.Hash {
	if h := b.hash.Load(); h != nil {
		return *h
	}
	h := b.header.Hash()
	b.hash.Store(&h)
	return h
}

func (b *Block) Size() uint64 {
	if s := b.size.Load(); s > 0 {
		return s
	}
	enc, _ := rlp.EncodeToBytes(b)
	b.size.Store(uint64(len(enc)))
	return uint64(len(enc))
}

// WithSeal returns a copy of the block carrying the given seal.
func (b *Block) WithSeal(s Seal) *Block {
	return &Block{header: b.header, txs: b.txs, lastCommit: b.lastCommit, lateCommits: b.lateCommits,
		seal: Seal{s.Alg, common.CopyBytes(s.PubKey), common.CopyBytes(s.Sig)}}
}

// LastCommit returns the carried parent certificate (nil once stored).
func (b *Block) LastCommit() *CommitCert { return b.lastCommit }

// WithLastCommit returns a copy carrying the parent's certificate.
func (b *Block) WithLastCommit(c *CommitCert) *Block {
	return &Block{header: b.header, txs: b.txs, seal: b.seal, lastCommit: c, lateCommits: b.lateCommits}
}

// LateCommits returns the carried proofs of LateSigners (nil once stored).
func (b *Block) LateCommits() []*CommitCert { return b.lateCommits }

// WithLateCommits returns a copy carrying proofs for the header's LateSigners.
func (b *Block) WithLateCommits(cs []*CommitCert) *Block {
	return &Block{header: b.header, txs: b.txs, seal: b.seal, lastCommit: b.lastCommit, lateCommits: cs}
}

// Stripped returns the form stored after commit: no seal, no last commit.
func (b *Block) Stripped() *Block { return &Block{header: b.header, txs: b.txs} }

// SealBlock signs the header hash with the proposer key.
func SealBlock(b *Block, key *pq.PrivateKey) (*Block, error) {
	sig, err := key.Sign(pq.DomainBlock, b.Hash().Bytes())
	if err != nil {
		return nil, err
	}
	pub := key.Public()
	return b.WithSeal(Seal{Alg: uint8(pub.Alg), PubKey: pub.Bytes, Sig: sig}), nil
}

var ErrBadSeal = errors.New("invalid block seal")

// VerifySeal checks the seal signature and that its key matches Proposer.
func (b *Block) VerifySeal() error {
	pub := pq.PublicKey{Alg: pq.Alg(b.seal.Alg), Bytes: b.seal.PubKey}
	if pub.Validate() != nil || pub.Address() != b.header.Proposer {
		return ErrBadSeal
	}
	if !pq.Verify(pub, pq.DomainBlock, b.Hash().Bytes(), b.seal.Sig) {
		return ErrBadSeal
	}
	return nil
}

func (b *Block) EncodeRLP(w io.Writer) error {
	return rlp.Encode(w, &extBlock{Header: b.header, Txs: b.txs, Seal: b.seal, LastCommit: b.lastCommit, LateCommits: b.lateCommits})
}

func (b *Block) DecodeRLP(s *rlp.Stream) error {
	var eb extBlock
	if err := s.Decode(&eb); err != nil {
		return err
	}
	if eb.Header == nil {
		return errors.New("block without header")
	}
	b.header, b.txs, b.seal, b.lastCommit, b.lateCommits = eb.Header, eb.Txs, eb.Seal, eb.LastCommit, eb.LateCommits
	return nil
}

// DeriveRoot computes the MPT root of an indexed list (tx / receipt root).
func DeriveRoot(list gethtypes.DerivableList) common.Hash {
	return gethtypes.DeriveSha(list, trie.NewStackTrie(nil))
}

func rlpHash(x interface{}) common.Hash {
	var buf bytes.Buffer
	rlp.Encode(&buf, x)
	return crypto.Keccak256Hash(buf.Bytes())
}

// RLPHashBytes is Keccak256 of raw bytes (helper for message ids).
func RLPHashBytes(b []byte) common.Hash { return crypto.Keccak256Hash(b) }
