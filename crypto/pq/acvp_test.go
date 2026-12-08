package pq

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// NIST ACVP known-answer tests for FIPS 205, run through this package's own
// API (key generation, private key decoding, Sign, SignDeterministic,
// Verify), not CIRCL's internals. The vectors are the SHAKE-128s/128f,
// external-interface, pure-mode groups of NIST ACVP-Server v1.1.0.38: the
// only path the chain uses (context string = our domain). testdata/
// extract_acvp.py regenerates the file from CIRCL's copy of the vectors.

type hexBytes []byte

func (h *hexBytes) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	d, err := hex.DecodeString(s)
	*h = d
	return err
}

type acvpVectors struct {
	Source    string `json:"source"`
	RawKeyGen []struct {
		TcID         int      `json:"tcId"`
		ParameterSet string   `json:"parameterSet"`
		SkSeed       hexBytes `json:"skSeed"`
		SkPrf        hexBytes `json:"skPrf"`
		PkSeed       hexBytes `json:"pkSeed"`
		Sk           hexBytes `json:"sk"`
		Pk           hexBytes `json:"pk"`
	} `json:"keyGen"`
	SigGen []struct {
		TcID          int      `json:"tcId"`
		ParameterSet  string   `json:"parameterSet"`
		Deterministic bool     `json:"deterministic"`
		Sk            hexBytes `json:"sk"`
		Message       hexBytes `json:"message"`
		Context       hexBytes `json:"context"`
		AddRand       hexBytes `json:"additionalRandomness"`
		Signature     hexBytes `json:"signature"`
	} `json:"sigGen"`
	Verify []struct {
		TcID         int      `json:"tcId"`
		ParameterSet string   `json:"parameterSet"`
		Pk           hexBytes `json:"pk"`
		Message      hexBytes `json:"message"`
		Context      hexBytes `json:"context"`
		Signature    hexBytes `json:"signature"`
		TestPassed   bool     `json:"testPassed"`
	} `json:"verify"`
}

func loadACVP(t *testing.T) *acvpVectors {
	t.Helper()
	f, err := os.Open("testdata/acvp_slhdsa_shake128.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	v := new(acvpVectors)
	if err := json.NewDecoder(zr).Decode(v); err != nil {
		t.Fatal(err)
	}
	if len(v.RawKeyGen) == 0 || len(v.SigGen) == 0 || len(v.Verify) == 0 {
		t.Fatal("empty vector file")
	}
	return v
}

func acvpAlg(t *testing.T, name string) Alg {
	t.Helper()
	switch name {
	case "SLH-DSA-SHAKE-128s":
		return AlgSLHDSASHAKE128s
	case "SLH-DSA-SHAKE-128f":
		return AlgSLHDSASHAKE128f
	}
	t.Fatalf("unexpected parameter set %q", name)
	return 0
}

func TestACVPKeyGen(t *testing.T) {
	for _, tc := range loadACVP(t).RawKeyGen {
		alg := acvpAlg(t, tc.ParameterSet)
		seed := bytes.Join([][]byte{tc.SkSeed, tc.SkPrf, tc.PkSeed}, nil)
		k, err := generate(alg, bytes.NewReader(seed))
		if err != nil {
			t.Fatalf("tc %d: %v", tc.TcID, err)
		}
		if !bytes.Equal(k.Bytes(), tc.Sk) || !bytes.Equal(k.Public().Bytes, tc.Pk) {
			t.Fatalf("tc %d %s: key pair differs from ACVP", tc.TcID, alg)
		}
		// Decoding the ACVP private key yields the same public key.
		k2, err := PrivateKeyFromBytes(alg, tc.Sk)
		if err != nil || !bytes.Equal(k2.Public().Bytes, tc.Pk) {
			t.Fatalf("tc %d %s: PrivateKeyFromBytes: %v", tc.TcID, alg, err)
		}
	}
}

func TestACVPSigGen(t *testing.T) {
	if testing.Short() {
		t.Skip("128s signing takes ~10 s")
	}
	var det, hedged int
	for _, tc := range loadACVP(t).SigGen {
		alg := acvpAlg(t, tc.ParameterSet)
		k, err := PrivateKeyFromBytes(alg, tc.Sk)
		if err != nil {
			t.Fatalf("tc %d: %v", tc.TcID, err)
		}
		domain := string(tc.Context) // FIPS 205 ctx: arbitrary bytes, 0..255
		var sig []byte
		if tc.Deterministic {
			sig, err = k.SignDeterministic(domain, tc.Message)
			det++
		} else {
			sig, err = k.signWith(bytes.NewReader(tc.AddRand), domain, tc.Message)
			hedged++
		}
		if err != nil {
			t.Fatalf("tc %d: %v", tc.TcID, err)
		}
		if !bytes.Equal(sig, tc.Signature) {
			t.Fatalf("tc %d %s deterministic=%v: signature differs from ACVP", tc.TcID, alg, tc.Deterministic)
		}
		if !Verify(k.Public(), domain, tc.Message, sig) {
			t.Fatalf("tc %d %s: own signature rejected", tc.TcID, alg)
		}
	}
	if det == 0 || hedged == 0 {
		t.Fatalf("vectors cover deterministic=%d hedged=%d", det, hedged)
	}
}

func TestACVPVerify(t *testing.T) {
	var accept, reject int
	for _, tc := range loadACVP(t).Verify {
		alg := acvpAlg(t, tc.ParameterSet)
		got := Verify(PublicKey{Alg: alg, Bytes: tc.Pk}, string(tc.Context), tc.Message, tc.Signature)
		if got != tc.TestPassed {
			t.Fatalf("tc %d %s: Verify = %v, ACVP expects %v", tc.TcID, alg, got, tc.TestPassed)
		}
		if got {
			accept++
		} else {
			reject++
		}
	}
	if accept == 0 || reject == 0 {
		t.Fatalf("vectors cover accept=%d reject=%d", accept, reject)
	}
}
