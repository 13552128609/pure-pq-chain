package pq

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/crypto/argon2"
)

// Keystore file format (v1). The private key is encrypted with
// AES-256-GCM under a key derived from the password with Argon2id.
// Both primitives are symmetric and keep >=128-bit security against
// Grover-style quantum search.
type keyFile struct {
	Version   int    `json:"version"`
	Address   string `json:"address"`
	Alg       string `json:"alg"`
	PublicKey string `json:"publicKey"`
	KDF       struct {
		Name    string `json:"name"`
		Salt    string `json:"salt"`
		Time    uint32 `json:"time"`
		Memory  uint32 `json:"memoryKiB"`
		Threads uint8  `json:"threads"`
	} `json:"kdf"`
	Cipher struct {
		Name       string `json:"name"`
		Nonce      string `json:"nonce"`
		Ciphertext string `json:"ciphertext"`
	} `json:"cipher"`
}

// KDF parameters. Light params are for tests / dev only.
type KDFParams struct {
	Time, MemoryKiB uint32
	Threads         uint8
}

var (
	StandardKDF = KDFParams{Time: 3, MemoryKiB: 64 * 1024, Threads: 4}
	LightKDF    = KDFParams{Time: 1, MemoryKiB: 8 * 1024, Threads: 1}
)

var ErrDecrypt = errors.New("keystore: could not decrypt key (wrong password?)")

// Bounds on Argon2id parameters accepted from a keystore file. The file is
// untrusted input: without bounds a crafted keystore makes the process
// allocate up to 4 TiB (memoryKiB is a uint32) or panic (time/threads = 0).
const (
	minKDFTime, maxKDFTime       = 1, 16
	minKDFMemKiB, maxKDFMemKiB   = 8 * 1024, 1024 * 1024 // 8 MiB .. 1 GiB
	minKDFThreads, maxKDFThreads = 1, 16
	minSaltLen, maxSaltLen       = 16, 64
)

var ErrKDFParams = errors.New("keystore: unsupported KDF parameters")

func checkKDF(p KDFParams) error {
	if p.Time < minKDFTime || p.Time > maxKDFTime ||
		p.MemoryKiB < minKDFMemKiB || p.MemoryKiB > maxKDFMemKiB ||
		p.Threads < minKDFThreads || p.Threads > maxKDFThreads {
		return fmt.Errorf("%w: time %d (%d-%d), memory %d KiB (%d-%d), threads %d (%d-%d)", ErrKDFParams,
			p.Time, minKDFTime, maxKDFTime, p.MemoryKiB, minKDFMemKiB, maxKDFMemKiB, p.Threads, minKDFThreads, maxKDFThreads)
	}
	return nil
}

// EncryptKey serialises k into an encrypted JSON keystore document.
func EncryptKey(k *PrivateKey, password string, p KDFParams) ([]byte, error) {
	if err := checkKDF(p); err != nil { // never write a file we would refuse to read
		return nil, err
	}
	salt := make([]byte, 32)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	dk := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, 32)
	aead, err := newGCM(dk)
	if err != nil {
		return nil, err
	}
	pub := k.Public()
	var f keyFile
	f.Version = 1
	f.Address = k.Address().Hex()
	f.Alg = k.alg.String()
	f.PublicKey = hex.EncodeToString(pub.Bytes)
	f.KDF.Name, f.KDF.Salt = "argon2id", hex.EncodeToString(salt)
	f.KDF.Time, f.KDF.Memory, f.KDF.Threads = p.Time, p.MemoryKiB, p.Threads
	f.Cipher.Name, f.Cipher.Nonce = "aes-256-gcm", hex.EncodeToString(nonce)
	// Bind the header fields into the AEAD so they cannot be swapped.
	ct := aead.Seal(nil, nonce, k.Bytes(), []byte(f.Address+"|"+f.Alg))
	f.Cipher.Ciphertext = hex.EncodeToString(ct)
	return json.MarshalIndent(&f, "", "  ")
}

// DecryptKey parses and decrypts a keystore document.
func DecryptKey(data []byte, password string) (*PrivateKey, error) {
	var f keyFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if f.Version != 1 || f.KDF.Name != "argon2id" || f.Cipher.Name != "aes-256-gcm" {
		return nil, fmt.Errorf("keystore: unsupported format")
	}
	alg, err := AlgByName(f.Alg)
	if err != nil {
		return nil, err
	}
	salt, err1 := hex.DecodeString(f.KDF.Salt)
	nonce, err2 := hex.DecodeString(f.Cipher.Nonce)
	ct, err3 := hex.DecodeString(f.Cipher.Ciphertext)
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	// Check everything cheap before the expensive key derivation.
	if err := checkKDF(KDFParams{Time: f.KDF.Time, MemoryKiB: f.KDF.Memory, Threads: f.KDF.Threads}); err != nil {
		return nil, err
	}
	if len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return nil, fmt.Errorf("%w: salt of %d bytes", ErrKDFParams, len(salt))
	}
	info, err := alg.info()
	if err != nil {
		return nil, err
	}
	if len(nonce) != 12 || len(ct) != info.skSize+16 { // AES-GCM nonce; private key + tag
		return nil, fmt.Errorf("keystore: malformed ciphertext")
	}
	dk := argon2.IDKey([]byte(password), salt, f.KDF.Time, f.KDF.Memory, f.KDF.Threads, 32)
	aead, err := newGCM(dk)
	if err != nil {
		return nil, err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, ErrDecrypt
	}
	raw, err := aead.Open(nil, nonce, ct, []byte(f.Address+"|"+f.Alg))
	if err != nil {
		return nil, ErrDecrypt
	}
	k, err := PrivateKeyFromBytes(alg, raw)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(k.Address().Hex(), f.Address) {
		return nil, fmt.Errorf("keystore: address mismatch")
	}
	return k, nil
}

// KeyFileAddress reads the (unencrypted) address field of a keystore file.
func KeyFileAddress(data []byte) (common.Address, error) {
	var f keyFile
	if err := json.Unmarshal(data, &f); err != nil {
		return common.Address{}, err
	}
	if !common.IsHexAddress(f.Address) {
		return common.Address{}, fmt.Errorf("keystore: bad address")
	}
	return common.HexToAddress(f.Address), nil
}

// LoadKeyFile reads and decrypts a keystore file from disk.
func LoadKeyFile(path, password string) (*PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecryptKey(data, password)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// KeyFilePublic reads the (unencrypted) public key of a keystore file.
func KeyFilePublic(data []byte) (PublicKey, error) {
	var f keyFile
	if err := json.Unmarshal(data, &f); err != nil {
		return PublicKey{}, err
	}
	alg, err := AlgByName(f.Alg)
	if err != nil {
		return PublicKey{}, err
	}
	b, err := hex.DecodeString(f.PublicKey)
	if err != nil {
		return PublicKey{}, err
	}
	pub := PublicKey{Alg: alg, Bytes: b}
	if err := pub.Validate(); err != nil {
		return PublicKey{}, err
	}
	if !strings.EqualFold(pub.Address().Hex(), f.Address) {
		return PublicKey{}, fmt.Errorf("keystore: public key does not match address")
	}
	return pub, nil
}
