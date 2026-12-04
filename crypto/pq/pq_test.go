package pq

import (
	"bytes"
	"testing"
)

func TestSignVerifyAllAlgs(t *testing.T) {
	for _, alg := range []Alg{AlgSLHDSASHAKE128s, AlgSLHDSASHAKE128f} {
		t.Run(alg.String(), func(t *testing.T) {
			k, err := GenerateKey(alg)
			if err != nil {
				t.Fatal(err)
			}
			msg := []byte("hello pq chain")
			sig, err := k.Sign(DomainTx, msg)
			if err != nil {
				t.Fatal(err)
			}
			if len(sig) != alg.SignatureSize() {
				t.Fatalf("sig size %d want %d", len(sig), alg.SignatureSize())
			}
			pub := k.Public()
			if !Verify(pub, DomainTx, msg, sig) {
				t.Fatal("valid signature rejected")
			}
			if Verify(pub, DomainBlock, msg, sig) {
				t.Fatal("signature accepted under wrong domain")
			}
			if Verify(pub, DomainTx, []byte("other"), sig) {
				t.Fatal("signature accepted for wrong message")
			}
			bad := bytes.Clone(sig)
			bad[100] ^= 1
			if Verify(pub, DomainTx, msg, bad) {
				t.Fatal("tampered signature accepted")
			}
			if Verify(pub, DomainTx, msg, sig[:len(sig)-1]) {
				t.Fatal("truncated signature accepted")
			}
			other := PublicKey{Alg: AlgSLHDSASHAKE128s + AlgSLHDSASHAKE128f - alg, Bytes: pub.Bytes}
			if Verify(other, DomainTx, msg, sig) {
				t.Fatal("signature accepted under wrong alg")
			}
		})
	}
}

func TestKeyFromSeedDeterministic(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, 32)
	a, err := KeyFromSeed(Default, seed)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := KeyFromSeed(Default, seed)
	if a.Address() != b.Address() || !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("seed derivation not deterministic")
	}
	c, _ := KeyFromSeed(AlgSLHDSASHAKE128f, seed)
	if c.Address() == a.Address() {
		t.Fatal("different algs must give different addresses")
	}
	if _, err := KeyFromSeed(Default, seed[:31]); err == nil {
		t.Fatal("short seed accepted")
	}
}

func TestPrivateKeyRoundTrip(t *testing.T) {
	k, _ := GenerateKey(Default)
	k2, err := PrivateKeyFromBytes(Default, k.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if k2.Address() != k.Address() {
		t.Fatal("address mismatch after round trip")
	}
	sig, _ := k2.Sign(DomainTx, []byte("x"))
	if !Verify(k.Public(), DomainTx, []byte("x"), sig) {
		t.Fatal("restored key produced bad signature")
	}
}

func TestKeystore(t *testing.T) {
	k, _ := GenerateKey(Default)
	data, err := EncryptKey(k, "pw", LightKDF)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("privateKey")) {
		t.Fatal("plaintext leaked")
	}
	if _, err := DecryptKey(data, "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	k2, err := DecryptKey(data, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if k2.Address() != k.Address() {
		t.Fatal("address mismatch")
	}
	addr, err := KeyFileAddress(data)
	if err != nil || addr != k.Address() {
		t.Fatal("KeyFileAddress failed")
	}
}

func benchAlg(b *testing.B, alg Alg) {
	k, _ := GenerateKey(alg)
	msg := bytes.Repeat([]byte{1}, 32)
	sig, _ := k.Sign(DomainTx, msg)
	b.Run("Sign", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			k.Sign(DomainTx, msg)
		}
	})
	b.Run("Verify", func(b *testing.B) {
		pub := k.Public()
		for i := 0; i < b.N; i++ {
			if !Verify(pub, DomainTx, msg, sig) {
				b.Fatal("verify failed")
			}
		}
	})
	b.Run("KeyGen", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			GenerateKey(alg)
		}
	})
}

func BenchmarkSHAKE128s(b *testing.B) { benchAlg(b, AlgSLHDSASHAKE128s) }
func BenchmarkSHAKE128f(b *testing.B) { benchAlg(b, AlgSLHDSASHAKE128f) }
