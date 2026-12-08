// Package pq wraps the NIST FIPS 205 stateless hash-based signature scheme
// (SLH-DSA) and derives chain addresses from SLH-DSA public keys.
//
// Only hash-based primitives are used here: SLH-DSA (SHAKE parameter sets)
// for signatures and SHAKE256 for address derivation and key seeding.
package pq

import (
	"crypto/rand"
	"crypto/sha3"
	"errors"
	"fmt"
	"io"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/common"
)

// Alg identifies a signature algorithm / parameter set on chain. It is
// carried in every transaction and block seal so new parameter sets can be
// added without changing the wire format.
type Alg uint8

const (
	AlgInvalid         Alg = 0
	AlgSLHDSASHAKE128s Alg = 1 // default for users, validators and nodes
	AlgSLHDSASHAKE128f Alg = 2 // faster signing, larger signatures
)

// Default is the parameter set used when none is specified.
const Default = AlgSLHDSASHAKE128s

// Domain separation strings, passed as the FIPS 205 "context" parameter so a
// signature produced for one purpose can never be replayed as another.
const (
	DomainTx    = "PQCHAIN/TX/v1"
	DomainBlock = "PQCHAIN/BLOCK/v1"
)

var (
	ErrUnknownAlg   = errors.New("pq: unknown signature algorithm")
	ErrBadPubKey    = errors.New("pq: malformed public key")
	ErrBadPrivKey   = errors.New("pq: malformed private key")
	ErrSeedTooShort = errors.New("pq: seed must be at least 32 bytes")
)

type algInfo struct {
	id      slhdsa.ID
	name    string
	pubSize int
	sigSize int
	skSize  int
}

var algs = map[Alg]algInfo{
	AlgSLHDSASHAKE128s: {slhdsa.SHAKE_128s, "SLH-DSA-SHAKE-128s", 32, 7856, 64},
	AlgSLHDSASHAKE128f: {slhdsa.SHAKE_128f, "SLH-DSA-SHAKE-128f", 32, 17088, 64},
}

func (a Alg) info() (algInfo, error) {
	i, ok := algs[a]
	if !ok {
		return algInfo{}, fmt.Errorf("%w: %d", ErrUnknownAlg, uint8(a))
	}
	return i, nil
}

// Valid reports whether a is a supported algorithm.
func (a Alg) Valid() bool { _, ok := algs[a]; return ok }

func (a Alg) String() string {
	if i, err := a.info(); err == nil {
		return i.name
	}
	return fmt.Sprintf("Alg(%d)", uint8(a))
}

// PublicKeySize / SignatureSize return the encoded sizes (0 if unknown).
func (a Alg) PublicKeySize() int { i, _ := a.info(); return i.pubSize }
func (a Alg) SignatureSize() int { i, _ := a.info(); return i.sigSize }

// AlgByName resolves "SLH-DSA-SHAKE-128s" style names.
func AlgByName(name string) (Alg, error) {
	for a, i := range algs {
		if i.name == name {
			return a, nil
		}
	}
	return AlgInvalid, fmt.Errorf("%w: %q", ErrUnknownAlg, name)
}

// PublicKey is an SLH-DSA public key tagged with its parameter set.
type PublicKey struct {
	Alg   Alg
	Bytes []byte
}

// PrivateKey is an SLH-DSA private key tagged with its parameter set.
type PrivateKey struct {
	alg Alg
	sk  slhdsa.PrivateKey
	pub PublicKey
}

// GenerateKey creates a fresh key pair using crypto/rand.
func GenerateKey(alg Alg) (*PrivateKey, error) {
	return generate(alg, rand.Reader)
}

// KeyFromSeed deterministically derives a key pair from a secret seed
// (>= 32 bytes). The seed is expanded with SHAKE256 under a fixed domain,
// so the same seed always yields the same key (used for mnemonics/tests).
func KeyFromSeed(alg Alg, seed []byte) (*PrivateKey, error) {
	if len(seed) < 32 {
		return nil, ErrSeedTooShort
	}
	x := sha3.NewSHAKE256()
	x.Write([]byte("PQCHAIN/KEYGEN/v1"))
	x.Write([]byte{byte(alg)})
	x.Write(seed)
	return generate(alg, x)
}

func generate(alg Alg, r io.Reader) (*PrivateKey, error) {
	info, err := alg.info()
	if err != nil {
		return nil, err
	}
	pub, sk, err := slhdsa.GenerateKey(r, info.id)
	if err != nil {
		return nil, err
	}
	pb, err := pub.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return &PrivateKey{alg: alg, sk: sk, pub: PublicKey{Alg: alg, Bytes: pb}}, nil
}

// PrivateKeyFromBytes decodes a private key produced by Bytes.
func PrivateKeyFromBytes(alg Alg, b []byte) (*PrivateKey, error) {
	info, err := alg.info()
	if err != nil {
		return nil, err
	}
	if len(b) != info.skSize {
		return nil, ErrBadPrivKey
	}
	sk := slhdsa.PrivateKey{ID: info.id}
	if err := sk.UnmarshalBinary(b); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadPrivKey, err)
	}
	pb, err := sk.PublicKey().MarshalBinary()
	if err != nil {
		return nil, err
	}
	return &PrivateKey{alg: alg, sk: sk, pub: PublicKey{Alg: alg, Bytes: pb}}, nil
}

func (k *PrivateKey) Alg() Alg { return k.alg }
func (k *PrivateKey) Public() PublicKey {
	return PublicKey{Alg: k.pub.Alg, Bytes: common.CopyBytes(k.pub.Bytes)}
}
func (k *PrivateKey) Address() common.Address { return k.pub.Address() }

// Bytes returns the raw FIPS 205 private key encoding (SK.seed||SK.prf||PK).
func (k *PrivateKey) Bytes() []byte {
	b, _ := k.sk.MarshalBinary()
	return b
}

// Sign produces a hedged (randomized) SLH-DSA signature over msg using
// domain as the FIPS 205 context string.
func (k *PrivateKey) Sign(domain string, msg []byte) ([]byte, error) {
	return k.signWith(rand.Reader, domain, msg)
}

// signWith is Sign with the FIPS 205 opt_rand read from r (tests feed the
// ACVP additionalRandomness through it).
func (k *PrivateKey) signWith(r io.Reader, domain string, msg []byte) ([]byte, error) {
	return slhdsa.SignRandomized(&k.sk, r, slhdsa.NewMessage(msg), []byte(domain))
}

// SignDeterministic produces the deterministic FIPS 205 signature. It is
// used for cross-implementation known-answer tests, not on chain.
func (k *PrivateKey) SignDeterministic(domain string, msg []byte) ([]byte, error) {
	return slhdsa.SignDeterministic(&k.sk, slhdsa.NewMessage(msg), []byte(domain))
}

// Verify checks sig over msg under domain. It never panics on malformed input.
func Verify(pub PublicKey, domain string, msg, sig []byte) bool {
	info, err := pub.Alg.info()
	if err != nil || len(pub.Bytes) != info.pubSize || len(sig) != info.sigSize {
		return false
	}
	pk := slhdsa.PublicKey{ID: info.id}
	if err := pk.UnmarshalBinary(pub.Bytes); err != nil {
		return false
	}
	return slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig, []byte(domain))
}

// Validate checks that the public key is well formed for its algorithm.
func (p PublicKey) Validate() error {
	info, err := p.Alg.info()
	if err != nil {
		return err
	}
	if len(p.Bytes) != info.pubSize {
		return ErrBadPubKey
	}
	return nil
}

// Address derives the 20-byte EVM-compatible account address:
//
//	addr = last20( SHAKE256("PQCHAIN/ADDR/v1" || alg || pubkey, 32) )
//
// Quantum security: ~2^80 for second preimage (forging someone's address).
func (p PublicKey) Address() common.Address {
	return AddressOf(p.Alg, p.Bytes)
}

// AddressOf is Address for raw inputs.
func AddressOf(alg Alg, pub []byte) common.Address {
	x := sha3.NewSHAKE256()
	x.Write([]byte("PQCHAIN/ADDR/v1"))
	x.Write([]byte{byte(alg)})
	x.Write(pub)
	var out [32]byte
	x.Read(out[:])
	return common.BytesToAddress(out[12:])
}
