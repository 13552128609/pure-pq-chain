//go:build openssl

package osslref

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

var testAlgs = []pq.Alg{pq.AlgSLHDSASHAKE128s, pq.AlgSLHDSASHAKE128f}

// TestCrossImplementation checks CIRCL and OpenSSL agree in both directions,
// and that deterministic signatures are byte-for-byte identical.
func TestCrossImplementation(t *testing.T) {
	t.Logf("OpenSSL runtime: %s", Version())
	for _, alg := range testAlgs {
		t.Run(alg.String(), func(t *testing.T) {
			for i := 0; i < 3; i++ {
				k, err := pq.GenerateKey(alg)
				if err != nil {
					t.Fatal(err)
				}
				msg := make([]byte, 1+i*97)
				rand.Read(msg)
				domain := pq.DomainTx
				if i == 2 {
					domain = ""
				}

				// CIRCL -> OpenSSL
				sig, _ := k.Sign(domain, msg)
				if !Verify(k.Public(), domain, msg, sig) {
					t.Fatal("OpenSSL rejected CIRCL signature")
				}
				if Verify(k.Public(), domain+"x", msg, sig) {
					t.Fatal("OpenSSL accepted wrong context")
				}
				// OpenSSL -> CIRCL
				osig, err := Sign(alg, k.Bytes(), domain, msg, false)
				if err != nil {
					t.Fatal(err)
				}
				if !pq.Verify(k.Public(), domain, msg, osig) {
					t.Fatal("CIRCL rejected OpenSSL signature")
				}
				// deterministic KAT: must be identical
				d1, _ := k.SignDeterministic(domain, msg)
				d2, err := Sign(alg, k.Bytes(), domain, msg, true)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(d1, d2) {
					t.Fatal("deterministic signatures differ between CIRCL and OpenSSL")
				}
			}
		})
	}
}

func BenchmarkOpenSSLSign128s(b *testing.B) {
	k, _ := pq.GenerateKey(pq.AlgSLHDSASHAKE128s)
	msg := make([]byte, 32)
	for i := 0; i < b.N; i++ {
		Sign(pq.AlgSLHDSASHAKE128s, k.Bytes(), pq.DomainTx, msg, false)
	}
}

func BenchmarkOpenSSLVerify128s(b *testing.B) {
	k, _ := pq.GenerateKey(pq.AlgSLHDSASHAKE128s)
	msg := make([]byte, 32)
	sig, _ := k.Sign(pq.DomainTx, msg)
	for i := 0; i < b.N; i++ {
		Verify(k.Public(), pq.DomainTx, msg, sig)
	}
}

func BenchmarkOpenSSLSign128f(b *testing.B) {
	k, _ := pq.GenerateKey(pq.AlgSLHDSASHAKE128f)
	msg := make([]byte, 32)
	for i := 0; i < b.N; i++ {
		Sign(pq.AlgSLHDSASHAKE128f, k.Bytes(), pq.DomainTx, msg, false)
	}
}
