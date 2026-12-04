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
	MinGasPrice *math.HexOrDecimal256             `json:"minGasPrice"`
	Validators  []Validator                       `json:"validators"`
	Alloc       map[common.Address]GenesisAccount `json:"alloc"`
	ExtraData   string                            `json:"extraData,omitempty"`
}

// Config is the runtime view of chain parameters derived from Genesis.
type Config struct {
	ChainID     *big.Int
	BlockPeriod uint64
	MinGasPrice *big.Int
	Validators  []common.Address
	ValKeys     map[common.Address]pq.PublicKey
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
	seen := map[common.Address]bool{}
	for i, v := range g.Validators {
		pub, err := v.PublicKey()
		if err != nil {
			return fmt.Errorf("genesis: validator %d: %w", i, err)
		}
		if pub.Address() != v.Address {
			return fmt.Errorf("genesis: validator %d address does not match public key", i)
		}
		if seen[v.Address] {
			return fmt.Errorf("genesis: duplicate validator %s", v.Address)
		}
		seen[v.Address] = true
	}
	return nil
}

// Config returns the runtime chain config.
func (g *Genesis) Config() *Config {
	c := &Config{
		ChainID:     new(big.Int).SetUint64(g.ChainID),
		BlockPeriod: g.BlockPeriod,
		MinGasPrice: new(big.Int),
		ValKeys:     map[common.Address]pq.PublicKey{},
	}
	if g.MinGasPrice != nil {
		c.MinGasPrice = (*big.Int)(g.MinGasPrice)
	}
	for _, v := range g.Validators {
		pub, _ := v.PublicKey()
		c.Validators = append(c.Validators, v.Address)
		c.ValKeys[v.Address] = pub
	}
	return c
}

// ProposerFor returns the validator expected to propose block number n
// (simple round robin; replaced by the BFT engine in M3).
func (c *Config) ProposerFor(n uint64) common.Address {
	return c.Validators[n%uint64(len(c.Validators))]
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
	h := &types.Header{
		Number:      0,
		Time:        g.Timestamp,
		StateRoot:   root,
		ReceiptRoot: types.EmptyRoot,
		GasLimit:    g.GasLimit,
		Extra:       extra,
	}
	return types.NewBlock(h, nil), nil
}
