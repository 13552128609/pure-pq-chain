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
	Extra          []byte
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

	hash atomic.Pointer[common.Hash]
	size atomic.Uint64
}

type extBlock struct {
	Header *Header
	Txs    []*Transaction
	Seal   Seal
}

// NewBlock assembles a block. TxRoot is (re)computed from txs.
func NewBlock(h *Header, txs []*Transaction) *Block {
	cp := *h
	cp.Extra = common.CopyBytes(h.Extra)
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
	return &Block{header: b.header, txs: b.txs, seal: Seal{s.Alg, common.CopyBytes(s.PubKey), common.CopyBytes(s.Sig)}}
}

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
	return rlp.Encode(w, &extBlock{Header: b.header, Txs: b.txs, Seal: b.seal})
}

func (b *Block) DecodeRLP(s *rlp.Stream) error {
	var eb extBlock
	if err := s.Decode(&eb); err != nil {
		return err
	}
	if eb.Header == nil {
		return errors.New("block without header")
	}
	b.header, b.txs, b.seal = eb.Header, eb.Txs, eb.Seal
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
