package p2p

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// NodeKeyAlg is the parameter set for node identity keys. Handshakes sign
// once per connection; 128f keeps that at tens of milliseconds.
const NodeKeyAlg = pq.AlgSLHDSASHAKE128f

type nodeKeyFile struct {
	Alg string `json:"alg"`
	Key string `json:"key"`
}

// SaveNodeKey writes k to path (mode 0600, plaintext like geth's nodekey).
func SaveNodeKey(path string, k *pq.PrivateKey) error {
	data, _ := json.Marshal(nodeKeyFile{Alg: k.Alg().String(), Key: hex.EncodeToString(k.Bytes())})
	return os.WriteFile(path, data, 0o600)
}

// LoadNodeKey reads a node key file.
func LoadNodeKey(path string) (*pq.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f nodeKeyFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	alg, err := pq.AlgByName(f.Alg)
	if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(f.Key)
	if err != nil {
		return nil, err
	}
	return pq.PrivateKeyFromBytes(alg, raw)
}

// LoadOrCreateNodeKey loads path, generating a new key if it does not exist.
func LoadOrCreateNodeKey(path string) (*pq.PrivateKey, error) {
	k, err := LoadNodeKey(path)
	if err == nil {
		return k, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if k, err = pq.GenerateKey(NodeKeyAlg); err != nil {
		return nil, err
	}
	return k, SaveNodeKey(path, k)
}
