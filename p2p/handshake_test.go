package p2p

import (
	"bytes"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func nodeKey(t *testing.T, b byte) *pq.PrivateKey {
	seed := bytes.Repeat([]byte{b}, 32)
	k, err := pq.KeyFromSeed(NodeKeyAlg, seed)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func hsCfg(k *pq.PrivateKey, psk []byte, allowed ...NodeID) *HandshakeConfig {
	m := map[NodeID]bool{}
	for _, a := range allowed {
		m[a] = true
	}
	return &HandshakeConfig{ChainID: 7, Genesis: common.Hash{1}, NodeKey: k, PSK: psk, Allowed: func(id NodeID) bool { return m[id] }}
}

type hsOut struct {
	res *handshakeResult
	err error
	c   *conn
}

// pair runs initiator and responder over an in-memory pipe.
func pair(t *testing.T, ini, resp *HandshakeConfig, trusted bool, expect NodeID) (hsOut, hsOut) {
	a, b := net.Pipe()
	ca, cb := newConn(a), newConn(b)
	ch := make(chan hsOut, 1)
	go func() {
		r, err := resp.respond(cb)
		if err != nil {
			cb.Close()
		}
		ch <- hsOut{r, err, cb}
	}()
	r, err := ini.initiate(ca, trusted, expect)
	if err != nil {
		ca.Close()
	}
	return hsOut{r, err, ca}, <-ch
}

var psk = bytes.Repeat([]byte{0x42}, 32)

func TestTrustedHandshakeAndEncryption(t *testing.T) {
	ka, kb := nodeKey(t, 1), nodeKey(t, 2)
	i, r := pair(t, hsCfg(ka, psk, kb.Address()), hsCfg(kb, psk, ka.Address()), true, kb.Address())
	if i.err != nil || r.err != nil {
		t.Fatalf("handshake: %v / %v", i.err, r.err)
	}
	if !i.res.Trusted || i.res.ID != kb.Address() || r.res.ID != ka.Address() {
		t.Fatal("wrong identities")
	}
	if !i.c.encrypted() || !r.c.encrypted() {
		t.Fatal("trusted link not encrypted")
	}
	// Round trip a message both ways.
	go i.c.WriteMsg(msgStatus, &statusMsg{Head: 9})
	code, _, err := r.c.ReadMsg()
	if err != nil || code != msgStatus {
		t.Fatalf("read: %v", err)
	}
	go r.c.WriteMsg(msgStatus, &statusMsg{Head: 10})
	if code, _, err = i.c.ReadMsg(); err != nil || code != msgStatus {
		t.Fatalf("read back: %v", err)
	}
}

func TestTamperedFrameRejected(t *testing.T) {
	ka, kb := nodeKey(t, 1), nodeKey(t, 2)
	// Insert a man in the middle that flips one byte of the first post-handshake frame.
	a, mitmA := net.Pipe()
	mitmB, b := net.Pipe()
	var armed atomic.Bool
	relay := func(dst, src net.Conn, tamper bool) {
		buf := make([]byte, 1<<20)
		for {
			n, err := src.Read(buf)
			if err != nil {
				dst.Close()
				return
			}
			out := append([]byte(nil), buf[:n]...)
			if tamper && armed.Load() {
				out[n-1] ^= 1 // flip a bit in the GCM tag/ciphertext
			}
			if _, err := dst.Write(out); err != nil {
				return
			}
		}
	}
	go relay(mitmB, mitmA, true)
	go relay(mitmA, mitmB, false)
	ca, cb := newConn(a), newConn(b)
	errc := make(chan error, 1)
	go func() { _, err := hsCfg(kb, psk, ka.Address()).respond(cb); errc <- err }()
	if _, err := hsCfg(ka, psk, kb.Address()).initiate(ca, true, kb.Address()); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	go ca.WriteMsg(msgStatus, &statusMsg{Head: 1})
	if _, _, err := cb.ReadMsg(); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered frame not detected: %v", err)
	}
}

func TestHandshakeRejections(t *testing.T) {
	ka, kb, kc := nodeKey(t, 1), nodeKey(t, 2), nodeKey(t, 3)
	other := bytes.Repeat([]byte{0x43}, 32)

	cases := []struct {
		name    string
		ini     *HandshakeConfig
		resp    *HandshakeConfig
		trusted bool
		expect  NodeID
	}{
		{"wrong PSK", hsCfg(ka, other, kb.Address()), hsCfg(kb, psk, ka.Address()), true, kb.Address()},
		{"initiator not allowlisted", hsCfg(ka, psk, kb.Address()), hsCfg(kb, psk, kc.Address()), true, kb.Address()},
		{"responder is not expected node", hsCfg(ka, psk, kb.Address(), kc.Address()), hsCfg(kb, psk, ka.Address()), true, kc.Address()},
		{"responder has no PSK", hsCfg(ka, psk, kb.Address()), hsCfg(kb, nil), true, kb.Address()},
		{"wrong genesis", hsCfg(ka, nil), &HandshakeConfig{ChainID: 7, Genesis: common.Hash{2}, NodeKey: kb}, false, NodeID{}},
		{"self connection", hsCfg(ka, psk, ka.Address()), hsCfg(ka, psk, ka.Address()), true, ka.Address()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i, r := pair(t, tc.ini, tc.resp, tc.trusted, tc.expect)
			if i.err == nil && r.err == nil {
				t.Fatal("handshake unexpectedly succeeded")
			}
		})
	}
}

func TestPublicHandshakeIsPlaintext(t *testing.T) {
	ka, kb := nodeKey(t, 1), nodeKey(t, 2)
	i, r := pair(t, hsCfg(ka, nil), hsCfg(kb, psk), false, NodeID{})
	if i.err != nil || r.err != nil {
		t.Fatalf("%v / %v", i.err, r.err)
	}
	if i.res.Trusted || i.c.encrypted() || r.res.ID != (NodeID{}) {
		t.Fatal("public link must be unauthenticated plaintext")
	}
}

// A replayed trusted hello (valid MAC) must not make the responder sign:
// the responder waits for the initiator's signature over a transcript that
// includes the responder's fresh nonce.
func TestReplayedHelloGetsNoSignature(t *testing.T) {
	ka, kb := nodeKey(t, 1), nodeKey(t, 2)
	a, b := net.Pipe()
	ca, cb := newConn(a), newConn(b)
	ini := hsCfg(ka, psk, kb.Address())
	h, _ := ini.makeHello(true)
	done := make(chan error, 1)
	go func() { _, err := hsCfg(kb, psk, ka.Address()).respond(cb); done <- err }()
	go ca.WriteMsg(msgHello, &h)
	if _, err := readHello(ca); err != nil { // responder's hello
		t.Fatal(err)
	}
	// Attacker cannot produce the initiator's auth; send garbage and expect no auth back.
	go ca.WriteMsg(msgAuth, &authMsg{Sig: make([]byte, NodeKeyAlg.SignatureSize())})
	if err := <-done; err == nil {
		t.Fatal("responder accepted forged auth")
	}
}
