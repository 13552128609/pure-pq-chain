// Package types defines PQ-Chain transactions, blocks and receipts.
package types

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// MaxTxSize bounds the encoded size of a transaction (signature included).
const MaxTxSize = 256 * 1024 // room for a validator change carrying 7+ SLH-DSA-128f approvals

var (
	ErrInvalidSig     = errors.New("invalid transaction signature")
	ErrWrongChainID   = errors.New("wrong chain id")
	ErrTxTooLarge     = errors.New("transaction too large")
	ErrBadPubKey      = errors.New("invalid public key")
	ErrUnsupportedAlg = errors.New("unsupported signature algorithm")
)

// TxData is the consensus encoding of a transaction. There is no ECDSA
// v/r/s: the sender is derived from PubKey, which is authenticated by an
// SLH-DSA signature over SigningHash.
type TxData struct {
	ChainID  *big.Int
	Nonce    uint64
	GasPrice *big.Int
	Gas      uint64
	To       *common.Address `rlp:"nil"` // nil = contract creation (not yet enabled)
	Value    *big.Int
	Data     []byte
	Alg      uint8
	PubKey   []byte
	Sig      []byte
}

// unsignedTx is the payload covered by the signature.
type unsignedTx struct {
	ChainID  *big.Int
	Nonce    uint64
	GasPrice *big.Int
	Gas      uint64
	To       *common.Address `rlp:"nil"`
	Value    *big.Int
	Data     []byte
	Alg      uint8
	PubKey   []byte
}

// Transaction is an immutable signed transaction.
type Transaction struct {
	inner TxData

	hash     atomic.Pointer[common.Hash]
	size     atomic.Uint64
	verified atomic.Pointer[common.Address] // cached sender after successful Verify
}

// NewTx builds an unsigned transaction. Call SignTx to sign it.
func NewTx(d TxData) *Transaction {
	cp := d
	cp.ChainID = bigOrZero(d.ChainID)
	cp.GasPrice = bigOrZero(d.GasPrice)
	cp.Value = bigOrZero(d.Value)
	if d.To != nil {
		to := *d.To
		cp.To = &to
	}
	cp.Data = common.CopyBytes(d.Data)
	cp.PubKey = common.CopyBytes(d.PubKey)
	cp.Sig = common.CopyBytes(d.Sig)
	return &Transaction{inner: cp}
}

func bigOrZero(b *big.Int) *big.Int {
	if b == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(b)
}

// SignTx returns a copy of tx carrying key's public key and signature.
func SignTx(tx *Transaction, key *pq.PrivateKey) (*Transaction, error) {
	d := tx.inner
	pub := key.Public()
	d.Alg = uint8(pub.Alg)
	d.PubKey = pub.Bytes
	d.Sig = nil
	unsigned := NewTx(d)
	sig, err := key.Sign(pq.DomainTx, unsigned.SigningHash().Bytes())
	if err != nil {
		return nil, err
	}
	d.Sig = sig
	return NewTx(d), nil
}

func (tx *Transaction) ChainID() *big.Int  { return new(big.Int).Set(tx.inner.ChainID) }
func (tx *Transaction) Nonce() uint64      { return tx.inner.Nonce }
func (tx *Transaction) GasPrice() *big.Int { return new(big.Int).Set(tx.inner.GasPrice) }
func (tx *Transaction) Gas() uint64        { return tx.inner.Gas }
func (tx *Transaction) Value() *big.Int    { return new(big.Int).Set(tx.inner.Value) }
func (tx *Transaction) Data() []byte       { return common.CopyBytes(tx.inner.Data) }
func (tx *Transaction) Alg() pq.Alg        { return pq.Alg(tx.inner.Alg) }
func (tx *Transaction) PubKey() []byte     { return common.CopyBytes(tx.inner.PubKey) }
func (tx *Transaction) Signature() []byte  { return common.CopyBytes(tx.inner.Sig) }
func (tx *Transaction) DataLen() int       { return len(tx.inner.Data) }
func (tx *Transaction) To() *common.Address {
	if tx.inner.To == nil {
		return nil
	}
	to := *tx.inner.To
	return &to
}

// Cost returns gas*gasPrice + value.
func (tx *Transaction) Cost() *big.Int {
	c := new(big.Int).Mul(tx.inner.GasPrice, new(big.Int).SetUint64(tx.inner.Gas))
	return c.Add(c, tx.inner.Value)
}

// From returns the claimed sender (derived from the embedded public key).
// It does NOT verify the signature; use Verify for that.
func (tx *Transaction) From() common.Address {
	return pq.AddressOf(pq.Alg(tx.inner.Alg), tx.inner.PubKey)
}

// SigningHash is Keccak256(RLP(unsigned fields incl. alg and pubkey)).
func (tx *Transaction) SigningHash() common.Hash {
	d := tx.inner
	return rlpHash(&unsignedTx{d.ChainID, d.Nonce, d.GasPrice, d.Gas, d.To, d.Value, d.Data, d.Alg, d.PubKey})
}

// Hash is Keccak256 of the full encoding (signature included).
func (tx *Transaction) Hash() common.Hash {
	if h := tx.hash.Load(); h != nil {
		return *h
	}
	h := rlpHash(&tx.inner)
	tx.hash.Store(&h)
	return h
}

// Size returns the encoded size in bytes.
func (tx *Transaction) Size() uint64 {
	if s := tx.size.Load(); s > 0 {
		return s
	}
	b, _ := rlp.EncodeToBytes(&tx.inner)
	tx.size.Store(uint64(len(b)))
	return uint64(len(b))
}

// Verify checks chain id, encoding bounds and the SLH-DSA signature and
// returns the authenticated sender. Successful results are cached, so the
// expensive check runs once per transaction object.
func (tx *Transaction) Verify(chainID *big.Int) (common.Address, error) {
	if tx.inner.ChainID.Cmp(chainID) != 0 {
		return common.Address{}, ErrWrongChainID
	}
	if a := tx.verified.Load(); a != nil {
		return *a, nil
	}
	if err := tx.SanityCheck(); err != nil {
		return common.Address{}, err
	}
	pub := pq.PublicKey{Alg: pq.Alg(tx.inner.Alg), Bytes: tx.inner.PubKey}
	if !pq.Verify(pub, pq.DomainTx, tx.SigningHash().Bytes(), tx.inner.Sig) {
		return common.Address{}, ErrInvalidSig
	}
	from := pub.Address()
	tx.verified.Store(&from)
	return from, nil
}

// SanityCheck performs the cheap stateless checks (no signature verification).
func (tx *Transaction) SanityCheck() error {
	if tx.Size() > MaxTxSize {
		return ErrTxTooLarge
	}
	alg := pq.Alg(tx.inner.Alg)
	if !alg.Valid() {
		return ErrUnsupportedAlg
	}
	if len(tx.inner.PubKey) != alg.PublicKeySize() {
		return ErrBadPubKey
	}
	if len(tx.inner.Sig) != alg.SignatureSize() {
		return ErrInvalidSig
	}
	if tx.inner.ChainID.Sign() < 0 || tx.inner.GasPrice.Sign() < 0 || tx.inner.Value.Sign() < 0 {
		return errors.New("negative value field")
	}
	if tx.inner.Value.BitLen() > 256 || tx.inner.GasPrice.BitLen() > 256 {
		return errors.New("value field exceeds 256 bits")
	}
	return nil
}

// EncodeRLP / DecodeRLP implement rlp.Encoder / rlp.Decoder.
func (tx *Transaction) EncodeRLP(w io.Writer) error { return rlp.Encode(w, &tx.inner) }

func (tx *Transaction) DecodeRLP(s *rlp.Stream) error {
	var d TxData
	if err := s.Decode(&d); err != nil {
		return err
	}
	tx.inner = d
	tx.inner.ChainID = bigOrZero(d.ChainID)
	tx.inner.GasPrice = bigOrZero(d.GasPrice)
	tx.inner.Value = bigOrZero(d.Value)
	return nil
}

// MarshalBinary / UnmarshalBinary give the raw wire format used by
// eth_sendRawTransaction.
func (tx *Transaction) MarshalBinary() ([]byte, error) { return rlp.EncodeToBytes(&tx.inner) }

func (tx *Transaction) UnmarshalBinary(b []byte) error {
	if len(b) > MaxTxSize {
		return ErrTxTooLarge
	}
	var t Transaction
	if err := rlp.DecodeBytes(b, &t); err != nil {
		return fmt.Errorf("decode tx: %w", err)
	}
	tx.inner = t.inner
	return nil
}

// Transactions implements DerivableList for computing the tx root.
type Transactions []*Transaction

func (s Transactions) Len() int { return len(s) }
func (s Transactions) EncodeIndex(i int, w *bytes.Buffer) {
	rlp.Encode(w, &s[i].inner)
}
