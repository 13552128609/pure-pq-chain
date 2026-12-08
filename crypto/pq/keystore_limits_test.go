package pq

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// A crafted keystore must not make DecryptKey allocate gigabytes, spin for
// minutes or panic: KDF parameters are checked before the derivation runs.
func TestKeystoreRejectsHostileKDF(t *testing.T) {
	k, _ := GenerateKey(Default)
	good, err := EncryptKey(k, "pw", LightKDF)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(m map[string]interface{})) []byte {
		var m map[string]interface{}
		json.Unmarshal(good, &m)
		f(m)
		out, _ := json.Marshal(m)
		return out
	}
	kdf := func(m map[string]interface{}) map[string]interface{} { return m["kdf"].(map[string]interface{}) }
	cases := map[string][]byte{
		"time 0":          mutate(func(m map[string]interface{}) { kdf(m)["time"] = 0 }),
		"threads 0":       mutate(func(m map[string]interface{}) { kdf(m)["threads"] = 0 }),
		"memory 0":        mutate(func(m map[string]interface{}) { kdf(m)["memoryKiB"] = 0 }),
		"memory 4 TiB":    mutate(func(m map[string]interface{}) { kdf(m)["memoryKiB"] = uint32(0xFFFFFFFF) }),
		"time 1e9":        mutate(func(m map[string]interface{}) { kdf(m)["time"] = 1_000_000_000 }),
		"threads 255":     mutate(func(m map[string]interface{}) { kdf(m)["threads"] = 255 }),
		"short salt":      mutate(func(m map[string]interface{}) { kdf(m)["salt"] = "00" }),
		"long ciphertext": mutate(func(m map[string]interface{}) { m["cipher"].(map[string]interface{})["ciphertext"] = "00" }),
	}
	for name, data := range cases {
		start := time.Now()
		_, err := DecryptKey(data, "pw")
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		if errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s: reached decryption (%v); want a parameter error first", name, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%s: took %s", name, d)
		}
	}
	// Writing a keystore with out-of-range parameters is refused too.
	if _, err := EncryptKey(k, "pw", KDFParams{Time: 1, MemoryKiB: 1, Threads: 1}); !errors.Is(err, ErrKDFParams) {
		t.Fatalf("EncryptKey with tiny memory: %v", err)
	}
	// Both shipped parameter sets stay valid.
	for _, p := range []KDFParams{StandardKDF, LightKDF} {
		if err := checkKDF(p); err != nil {
			t.Fatal(err)
		}
	}
}
