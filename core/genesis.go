package core

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// Validator is a block producer identity registered at genesis.
type Validator struct {
	Address common.Address `json:"address"`
	Alg     string         `json:"alg"`
	PubKey  string         `json:"pubKey"` // hex
	NodeID  common.Address `json:"nodeId"` // P2P identity allowed on trusted links
}

// Record converts the JSON form into the on-chain record.
func (v Validator) Record() (types.ValidatorRecord, error) {
	pub, err := v.PublicKey()
	if err != nil {
		return types.ValidatorRecord{}, err
	}
	r := types.ValidatorRecord{Address: v.Address, Alg: uint8(pub.Alg), PubKey: pub.Bytes, NodeID: v.NodeID}
	return r, r.Validate()
}

// ValidatorFromRecord is the inverse of Record.
func ValidatorFromRecord(r types.ValidatorRecord) Validator {
	return Validator{Address: r.Address, Alg: pq.Alg(r.Alg).String(), PubKey: hex.EncodeToString(r.PubKey), NodeID: r.NodeID}
}

// PublicKey decodes the validator key.
func (v Validator) PublicKey() (pq.PublicKey, error) {
	alg, err := pq.AlgByName(v.Alg)
	if err != nil {
		return pq.PublicKey{}, err
	}
	b, err := hex.DecodeString(strings.TrimPrefix(v.PubKey, "0x"))
	if err != nil {
		return pq.PublicKey{}, err
	}
	pub := pq.PublicKey{Alg: alg, Bytes: b}
	return pub, pub.Validate()
}

// GenesisAccount is an initial balance allocation.
type GenesisAccount struct {
	Balance *math.HexOrDecimal256 `json:"balance"`
}

// Genesis describes the chain's initial state and parameters.
type Genesis struct {
	ChainID     uint64                            `json:"chainId"`
	Timestamp   uint64                            `json:"timestamp"`
	GasLimit    uint64                            `json:"gasLimit"`
	BlockPeriod uint64                            `json:"blockPeriod"` // seconds
	EpochLength uint64                            `json:"epochLength"` // blocks; validator changes apply at epoch boundaries
	MinGasPrice *math.HexOrDecimal256             `json:"minGasPrice"`
	Validators  []Validator                       `json:"validators"`
	Alloc       map[common.Address]GenesisAccount `json:"alloc"`
	ExtraData   string                            `json:"extraData,omitempty"`
}

// Config is the runtime view of chain parameters derived from Genesis.
type Config struct {
	ChainID     *big.Int
	BlockPeriod uint64
	EpochLength uint64
	MinGasPrice *big.Int
}

// DefaultEpochLength is one day of 5-second blocks.
const DefaultEpochLength = 17280

// CertInterval: commit certificates of blocks at multiples of this height
// (and of epoch ends, and the head) are kept; all others are pruned.
const CertInterval = 128

// EpochOf returns the epoch of block h (genesis is epoch 0, as is 1..L).
func (c *Config) EpochOf(h uint64) uint64 {
	if h == 0 {
		return 0
	}
	return (h - 1) / c.EpochLength
}

// IsEpochEnd reports whether h is the last block of its epoch.
func (c *Config) IsEpochEnd(h uint64) bool { return h > 0 && h%c.EpochLength == 0 }

// IsAnchor reports whether the commit certificate of h is kept forever.
func (c *Config) IsAnchor(h uint64) bool { return h%CertInterval == 0 || c.IsEpochEnd(h) }

// NextAnchor returns the smallest anchor >= h.
func (c *Config) NextAnchor(h uint64) uint64 {
	a := (h + CertInterval - 1) / CertInterval * CertInterval
	if e := (h + c.EpochLength - 1) / c.EpochLength * c.EpochLength; e < a {
		a = e
	}
	if a < h {
		a = h
	}
	return a
}

// LoadGenesis reads a genesis JSON file.
func LoadGenesis(path string) (*Genesis, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	g := new(Genesis)
	if err := json.Unmarshal(data, g); err != nil {
		return nil, fmt.Errorf("parse genesis: %w", err)
	}
	return g, g.Validate()
}

// Validate checks internal consistency.
func (g *Genesis) Validate() error {
	if g.ChainID == 0 {
		return errors.New("genesis: chainId must be set")
	}
	if g.BlockPeriod == 0 {
		return errors.New("genesis: blockPeriod must be >= 1")
	}
	if g.GasLimit < TxBaseGas {
		return errors.New("genesis: gasLimit too low")
	}
	if len(g.Validators) == 0 {
		return errors.New("genesis: at least one validator required")
	}
	if _, err := g.ValidatorSet(); err != nil {
		return fmt.Errorf("genesis: %w", err)
	}
	return nil
}

// ValidatorSet returns the epoch-0 validator set.
func (g *Genesis) ValidatorSet() (*ValidatorSet, error) {
	var recs []types.ValidatorRecord
	for i, v := range g.Validators {
		r, err := v.Record()
		if err != nil {
			return nil, fmt.Errorf("validator %d: %w", i, err)
		}
		recs = append(recs, r)
	}
	return NewValidatorSet(recs)
}

// Config returns the runtime chain config.
func (g *Genesis) Config() *Config {
	c := &Config{
		ChainID:     new(big.Int).SetUint64(g.ChainID),
		BlockPeriod: g.BlockPeriod,
		EpochLength: g.EpochLength,
		MinGasPrice: new(big.Int),
	}
	if c.EpochLength == 0 {
		c.EpochLength = DefaultEpochLength
	}
	if g.MinGasPrice != nil {
		c.MinGasPrice = (*big.Int)(g.MinGasPrice)
	}
	return c
}

// ToBlock writes the allocations into statedb and returns the genesis block.
func (g *Genesis) ToBlock(db *state.StateDB) (*types.Block, error) {
	for addr, acc := range g.Alloc {
		if acc.Balance == nil {
			continue
		}
		bal, overflow := uint256.FromBig((*big.Int)(acc.Balance))
		if overflow {
			return nil, fmt.Errorf("genesis: balance overflow for %s", addr)
		}
		db.AddBalance(addr, bal, tracing.BalanceIncreaseGenesisBalance)
	}
	root, err := db.Commit(Rules, 0)
	if err != nil {
		return nil, err
	}
	extra, _ := hex.DecodeString(strings.TrimPrefix(g.ExtraData, "0x"))
	vs, err := g.ValidatorSet()
	if err != nil {
		return nil, err
	}
	h := &types.Header{
		ValidatorsHash: vs.Hash(),
		Number:         0,
		Time:           g.Timestamp,
		StateRoot:      root,
		ReceiptRoot:    types.EmptyRoot,
		GasLimit:       g.GasLimit,
		Extra:          extra,
	}
	return types.NewBlock(h, nil), nil
}
