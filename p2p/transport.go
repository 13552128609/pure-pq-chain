// Package p2p implements PQ-Chain's post-quantum peer-to-peer layer
// ("option C": no lattice crypto, no key exchange at all).
//
// Two link kinds share one wire format:
//
//   - Trusted links (validator <-> validator, validator <-> own sentry).
//     Both ends hold a pre-shared 256-bit key (PSK) distributed out of band
//     and know each other's node identity (SLH-DSA public key hash).
//     The hellos are authenticated with HMAC-SHA3-256(PSK), so nobody without
//     the PSK can make a node perform an (expensive) SLH-DSA signature. Each
//     side then signs the handshake transcript with its SLH-DSA node key
//     (initiator first, so a replayed hello can never trigger a signature).
//     Traffic keys = HKDF-SHA3-256(PSK, transcript); frames are sealed with
//     AES-256-GCM. Everything is symmetric or hash-based.
//
//   - Public links (sentries <-> anyone). Plaintext frames, no identity
//     proof. Safety comes from content signatures: every transaction carries
//     an SLH-DSA signature and every block a proposer seal checked against
//     the genesis validator set, so a man in the middle can only drop or
//     delay data — which it could do at the IP layer anyway.
package p2p

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha3"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

const (
	ProtocolVersion  = 1
	MaxFrameSize     = 8 * 1024 * 1024
	handshakeTimeout = 10 * time.Second
	DomainP2P        = "PQCHAIN/P2P/v1"
	PSKSize          = 32
)

var (
	ErrFrameTooLarge = errors.New("p2p: frame too large")
	ErrHandshake     = errors.New("p2p: handshake failed")
	ErrDecrypt       = errors.New("p2p: frame authentication failed")
)

// NodeID identifies a node: the address derived from its SLH-DSA node key.
type NodeID = common.Address

// conn is a framed message connection, optionally AEAD-protected.
//
// Plain frame:     len(u32) || code(u8) || rlp-payload
// Encrypted frame: len(u32) || AES-256-GCM(key, nonce=ctr, code||payload, ad=len)
type conn struct {
	fd net.Conn

	rmu, wmu       sync.Mutex
	rAEAD, wAEAD   cipher.AEAD
	rCount, wCount uint64
}

func newConn(fd net.Conn) *conn { return &conn{fd: fd} }

func (c *conn) setKeys(readKey, writeKey []byte) error {
	r, err := newGCM(readKey)
	if err != nil {
		return err
	}
	w, err := newGCM(writeKey)
	if err != nil {
		return err
	}
	c.rmu.Lock()
	c.rAEAD = r
	c.rmu.Unlock()
	c.wmu.Lock()
	c.wAEAD = w
	c.wmu.Unlock()
	return nil
}

func (c *conn) encrypted() bool {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.wAEAD != nil
}

func gcmNonce(ctr uint64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], ctr)
	return n
}

// WriteMsg encodes val with RLP and sends it as one frame.
func (c *conn) WriteMsg(code byte, val interface{}) error {
	payload, err := rlp.EncodeToBytes(val)
	if err != nil {
		return err
	}
	body := append([]byte{code}, payload...)

	c.wmu.Lock()
	defer c.wmu.Unlock()
	size := len(body)
	if c.wAEAD != nil {
		size += c.wAEAD.Overhead()
	}
	if size > MaxFrameSize {
		return ErrFrameTooLarge
	}
	hdr := binary.BigEndian.AppendUint32(nil, uint32(size))
	if c.wAEAD != nil {
		body = c.wAEAD.Seal(nil, gcmNonce(c.wCount), body, hdr)
		c.wCount++
	}
	c.fd.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err = c.fd.Write(append(hdr, body...))
	return err
}

// ReadMsg reads one frame and returns its code and raw RLP payload.
func (c *conn) ReadMsg() (byte, []byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c.fd, hdr); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(hdr)
	if size == 0 || size > MaxFrameSize {
		return 0, nil, ErrFrameTooLarge
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(c.fd, body); err != nil {
		return 0, nil, err
	}
	if c.rAEAD != nil {
		pt, err := c.rAEAD.Open(body[:0], gcmNonce(c.rCount), body, hdr)
		if err != nil {
			return 0, nil, ErrDecrypt
		}
		c.rCount++
		body = pt
	}
	if len(body) == 0 {
		return 0, nil, errors.New("p2p: empty frame")
	}
	return body[0], body[1:], nil
}

func (c *conn) Close() error { return c.fd.Close() }

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// ---------------------------------------------------------------- handshake

type hello struct {
	Version uint64
	ChainID uint64
	Genesis common.Hash
	Trusted bool
	Nonce   [32]byte
	NodeAlg uint8  // trusted only
	NodePub []byte // trusted only
	MAC     []byte // HMAC-SHA3-256(PSK, rlp(hello with MAC=nil)), trusted only
}

type authMsg struct{ Sig []byte }

// HandshakeConfig carries local identity and policy.
type HandshakeConfig struct {
	ChainID uint64
	Genesis common.Hash
	NodeKey *pq.PrivateKey
	PSK     []byte            // nil = this node accepts no trusted links
	Allowed func(NodeID) bool // trusted peer allowlist
}

// handshakeResult describes the established session.
type handshakeResult struct {
	Trusted bool
	ID      NodeID // zero for public links
}

func helloMAC(psk []byte, h hello) []byte {
	h.MAC = nil
	enc, _ := rlp.EncodeToBytes(&h)
	m := hmac.New(func() hash.Hash { return sha3.New256() }, psk)
	m.Write([]byte(DomainP2P + "/hello"))
	m.Write(enc)
	return m.Sum(nil)
}

func transcript(initiator, responder hello) []byte {
	a, _ := rlp.EncodeToBytes(&initiator)
	b, _ := rlp.EncodeToBytes(&responder)
	h := sha3.New256()
	h.Write([]byte(DomainP2P + "/transcript"))
	h.Write(a)
	h.Write(b)
	return h.Sum(nil)
}

func (cfg *HandshakeConfig) makeHello(trusted bool) (hello, error) {
	h := hello{Version: ProtocolVersion, ChainID: cfg.ChainID, Genesis: cfg.Genesis, Trusted: trusted}
	if _, err := rand.Read(h.Nonce[:]); err != nil {
		return h, err
	}
	if trusted {
		pub := cfg.NodeKey.Public()
		h.NodeAlg, h.NodePub = uint8(pub.Alg), pub.Bytes
		h.MAC = helloMAC(cfg.PSK, h)
	}
	return h, nil
}

func (cfg *HandshakeConfig) checkHello(h hello, wantTrusted bool) error {
	if h.Version != ProtocolVersion || h.ChainID != cfg.ChainID || h.Genesis != cfg.Genesis {
		return fmt.Errorf("%w: incompatible peer (version/chain/genesis)", ErrHandshake)
	}
	if h.Trusted != wantTrusted {
		return fmt.Errorf("%w: link mode mismatch", ErrHandshake)
	}
	if !h.Trusted {
		return nil
	}
	if cfg.PSK == nil || !hmac.Equal(h.MAC, helloMAC(cfg.PSK, h)) {
		return fmt.Errorf("%w: bad PSK authentication", ErrHandshake)
	}
	pub := pq.PublicKey{Alg: pq.Alg(h.NodeAlg), Bytes: h.NodePub}
	if pub.Validate() != nil {
		return fmt.Errorf("%w: bad node key", ErrHandshake)
	}
	id := pub.Address()
	if id == cfg.NodeKey.Address() {
		return fmt.Errorf("%w: connected to self", ErrHandshake)
	}
	if cfg.Allowed == nil || !cfg.Allowed(id) {
		return fmt.Errorf("%w: node %s not in trusted allowlist", ErrHandshake, id)
	}
	return nil
}

func readHello(c *conn) (hello, error) {
	code, payload, err := c.ReadMsg()
	if err != nil {
		return hello{}, err
	}
	var h hello
	if code != msgHello || rlp.DecodeBytes(payload, &h) != nil {
		return hello{}, fmt.Errorf("%w: expected hello", ErrHandshake)
	}
	return h, nil
}

func trafficKeys(psk, tr []byte) (i2r, r2i []byte, err error) {
	if i2r, err = hkdf.Key(sha3.New256, psk, tr, DomainP2P+"/key/i2r", 32); err != nil {
		return
	}
	r2i, err = hkdf.Key(sha3.New256, psk, tr, DomainP2P+"/key/r2i", 32)
	return
}

func readAuth(c *conn, peer hello, tr []byte) error {
	code, payload, err := c.ReadMsg()
	if err != nil {
		return err
	}
	var a authMsg
	if code != msgAuth || rlp.DecodeBytes(payload, &a) != nil {
		return fmt.Errorf("%w: expected auth", ErrHandshake)
	}
	pub := pq.PublicKey{Alg: pq.Alg(peer.NodeAlg), Bytes: peer.NodePub}
	if !pq.Verify(pub, DomainP2P, tr, a.Sig) {
		return fmt.Errorf("%w: bad identity signature", ErrHandshake)
	}
	return nil
}

func sendAuth(c *conn, key *pq.PrivateKey, tr []byte) error {
	sig, err := key.Sign(DomainP2P, tr)
	if err != nil {
		return err
	}
	return c.WriteMsg(msgAuth, &authMsg{Sig: sig})
}

// initiate runs the dialer side. expect is the required remote ID for
// trusted links (zero = public link).
func (cfg *HandshakeConfig) initiate(c *conn, trusted bool, expect NodeID) (*handshakeResult, error) {
	c.fd.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.fd.SetDeadline(time.Time{})
	if trusted && cfg.PSK == nil {
		return nil, fmt.Errorf("%w: no PSK configured", ErrHandshake)
	}
	mine, err := cfg.makeHello(trusted)
	if err != nil {
		return nil, err
	}
	if err := c.WriteMsg(msgHello, &mine); err != nil {
		return nil, err
	}
	theirs, err := readHello(c)
	if err != nil {
		return nil, err
	}
	if err := cfg.checkHello(theirs, trusted); err != nil {
		return nil, err
	}
	if !trusted {
		return &handshakeResult{}, nil
	}
	id := pq.AddressOf(pq.Alg(theirs.NodeAlg), theirs.NodePub)
	if id != expect {
		return nil, fmt.Errorf("%w: expected node %s, got %s", ErrHandshake, expect, id)
	}
	tr := transcript(mine, theirs)
	i2r, r2i, err := trafficKeys(cfg.PSK, tr)
	if err != nil {
		return nil, err
	}
	if err := c.setKeys(r2i, i2r); err != nil {
		return nil, err
	}
	// Initiator proves identity first.
	if err := sendAuth(c, cfg.NodeKey, tr); err != nil {
		return nil, err
	}
	if err := readAuth(c, theirs, tr); err != nil {
		return nil, err
	}
	return &handshakeResult{Trusted: true, ID: id}, nil
}

// respond runs the listener side.
func (cfg *HandshakeConfig) respond(c *conn) (*handshakeResult, error) {
	c.fd.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.fd.SetDeadline(time.Time{})
	theirs, err := readHello(c)
	if err != nil {
		return nil, err
	}
	if err := cfg.checkHello(theirs, theirs.Trusted); err != nil {
		return nil, err
	}
	mine, err := cfg.makeHello(theirs.Trusted)
	if err != nil {
		return nil, err
	}
	if err := c.WriteMsg(msgHello, &mine); err != nil {
		return nil, err
	}
	if !theirs.Trusted {
		return &handshakeResult{}, nil
	}
	tr := transcript(theirs, mine)
	i2r, r2i, err := trafficKeys(cfg.PSK, tr)
	if err != nil {
		return nil, err
	}
	if err := c.setKeys(i2r, r2i); err != nil {
		return nil, err
	}
	// Verify the initiator before signing anything ourselves.
	if err := readAuth(c, theirs, tr); err != nil {
		return nil, err
	}
	if err := sendAuth(c, cfg.NodeKey, tr); err != nil {
		return nil, err
	}
	return &handshakeResult{Trusted: true, ID: pq.AddressOf(pq.Alg(theirs.NodeAlg), theirs.NodePub)}, nil
}

// ParsePSK decodes a hex PSK and checks its length.
func ParsePSK(s string) ([]byte, error) {
	b := common.FromHex(string(bytes.TrimSpace([]byte(s))))
	if len(b) != PSKSize {
		return nil, fmt.Errorf("p2p: PSK must be %d bytes hex", PSKSize)
	}
	return b, nil
}
