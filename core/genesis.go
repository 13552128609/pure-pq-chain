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
	Rewards     *RewardParams                     `json:"rewards,omitempty"`
	Alloc       map[common.Address]GenesisAccount `json:"alloc"`
	ExtraData   string                            `json:"extraData,omitempty"`
}

// Config is the runtime view of chain parameters derived from Genesis.
type Config struct {
	ChainID     *big.Int
	BlockPeriod uint64
	EpochLength uint64
	MinGasPrice *big.Int
	Rewards     RewardConfig
}

// RewardParams configures the validator incentive scheme (genesis JSON).
// Basis points (bps): 10000 = 100%. Omitted fields take the defaults below.
type RewardParams struct {
	ProposerShareBps     *uint64               `json:"proposerShareBps,omitempty"`     // proposer's cut of each block's fees (default 1000 = 10%)
	ProposerBonusBps     *uint64               `json:"proposerBonusBps,omitempty"`     // extra cut scaled by signatures included (default 500 = 5%)
	EpochReward          *math.HexOrDecimal256 `json:"epochReward,omitempty"`          // newly minted per epoch into the pool (default 0)
	ValidatorBond        *math.HexOrDecimal256 `json:"validatorBond,omitempty"`        // bond per validator (default 0 = no bond)
	SlashBps             *uint64               `json:"slashBps,omitempty"`             // bond share burned on double-sign (default 1000 = 10%)
	MinParticipationBps  *uint64               `json:"minParticipationBps,omitempty"`  // optional floor: below it the epoch reward is forfeited (default 0: pay is linear in participation)
	InactiveBps          *uint64               `json:"inactiveBps,omitempty"`          // below this the validator is flagged inactive (default 5000)
	JailEpochs           *uint64               `json:"jailEpochs,omitempty"`           // epochs without rewards after a double-sign (default 1)
	EvidenceMaxAgeEpochs *uint64               `json:"evidenceMaxAgeEpochs,omitempty"` // how old evidence may be (default 2)
	EvidenceRewardBps    *uint64               `json:"evidenceRewardBps,omitempty"`    // submitter's share of a slash (default 1000 = 10%)
}

// Check validates the parameters with defaults applied (see RewardConfig.Validate).
func (p *RewardParams) Check() error {
	c := p.resolve()
	return c.Validate()
}

// RewardConfig is RewardParams with defaults applied.
type RewardConfig struct {
	ProposerShareBps, ProposerBonusBps, SlashBps, MinParticipationBps, InactiveBps uint64
	EvidenceRewardBps                                                              uint64
	JailEpochs, EvidenceMaxAgeEpochs                                               uint64
	EpochReward, ValidatorBond                                                     *big.Int
}

func (p *RewardParams) resolve() RewardConfig {
	c := RewardConfig{ProposerShareBps: 1000, ProposerBonusBps: 500, SlashBps: 1000, MinParticipationBps: 0,
		InactiveBps: 5000, JailEpochs: 1, EvidenceMaxAgeEpochs: 2, EvidenceRewardBps: 1000,
		EpochReward: new(big.Int), ValidatorBond: new(big.Int)}
	if p == nil {
		return c
	}
	set := func(dst *uint64, v *uint64) {
		if v != nil {
			*dst = *v
		}
	}
	set(&c.ProposerShareBps, p.ProposerShareBps)
	set(&c.ProposerBonusBps, p.ProposerBonusBps)
	set(&c.SlashBps, p.SlashBps)
	set(&c.MinParticipationBps, p.MinParticipationBps)
	set(&c.InactiveBps, p.InactiveBps)
	set(&c.JailEpochs, p.JailEpochs)
	set(&c.EvidenceMaxAgeEpochs, p.EvidenceMaxAgeEpochs)
	set(&c.EvidenceRewardBps, p.EvidenceRewardBps)
	if p.EpochReward != nil {
		c.EpochReward = new(big.Int).Set((*big.Int)(p.EpochReward))
	}
	if p.ValidatorBond != nil {
		c.ValidatorBond = new(big.Int).Set((*big.Int)(p.ValidatorBond))
	}
	return c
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
	rc := g.Rewards.resolve()
	if err := rc.Validate(); err != nil {
		return fmt.Errorf("genesis: rewards: %w", err)
	}
	// Everything minted at genesis must fit comfortably in a uint256 balance:
	// allocations plus one bond per validator, with headroom for epoch rewards.
	total := new(big.Int)
	for addr, acc := range g.Alloc {
		if acc.Balance == nil {
			continue
		}
		b := (*big.Int)(acc.Balance)
		if b.Sign() < 0 {
			return fmt.Errorf("genesis: negative balance for %s", addr)
		}
		total.Add(total, b)
	}
	total.Add(total, new(big.Int).Mul(rc.ValidatorBond, big.NewInt(int64(len(g.Validators)))))
	if total.Cmp(maxGenesisSupply) >= 0 {
		return errors.New("genesis: allocations plus validator bonds exceed 2^200 wei")
	}
	return nil
}

// Upper bounds for genesis parameters. They are far above any sensible value
// and exist so that no arithmetic on balances can wrap a uint256.
var (
	maxGenesisSupply = new(big.Int).Lsh(big.NewInt(1), 200)
	maxEpochReward   = new(big.Int).Lsh(big.NewInt(1), 128)
)

const maxEpochCount = 1_000_000 // bound for jailEpochs / evidenceMaxAgeEpochs

// Validate rejects reward parameters that could make the incentive code pay
// out more than a pool holds (a uint256 balance would wrap) or burn other
// validators' bonds.
func (c *RewardConfig) Validate() error {
	for _, f := range []struct {
		name string
		v    uint64
	}{
		{"slashBps", c.SlashBps}, {"minParticipationBps", c.MinParticipationBps}, {"inactiveBps", c.InactiveBps},
		{"evidenceRewardBps", c.EvidenceRewardBps},
	} {
		if f.v > 10000 {
			return fmt.Errorf("%s %d > 10000", f.name, f.v)
		}
	}
	if c.ProposerShareBps > 10000 || c.ProposerBonusBps > 10000 || c.ProposerShareBps+c.ProposerBonusBps > 10000 {
		return fmt.Errorf("proposerShareBps + proposerBonusBps = %d + %d > 10000", c.ProposerShareBps, c.ProposerBonusBps)
	}
	if c.JailEpochs > maxEpochCount || c.EvidenceMaxAgeEpochs > maxEpochCount {
		return fmt.Errorf("jailEpochs / evidenceMaxAgeEpochs must be <= %d", maxEpochCount)
	}
	if c.ValidatorBond.Sign() < 0 || c.EpochReward.Sign() < 0 {
		return errors.New("validatorBond and epochReward must not be negative")
	}
	if c.ValidatorBond.Cmp(maxGenesisSupply) >= 0 {
		return errors.New("validatorBond must be < 2^200 wei")
	}
	if c.EpochReward.Cmp(maxEpochReward) >= 0 {
		return errors.New("epochReward must be < 2^128 wei")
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
	c.Rewards = g.Rewards.resolve()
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
	// System accounts get nonce 1 so EIP-161 never deletes them as empty.
	for _, a := range []common.Address{types.FeePoolAddress, types.BondAddress, types.RewardsAddress, types.EvidenceAddress} {
		db.SetNonce(a, 1, tracing.NonceChangeGenesis)
	}
	// Genesis validators' bonds are minted into the bond account.
	if bond := g.Config().Rewards.ValidatorBond; bond.Sign() > 0 {
		for _, v := range g.Validators {
			addBond(db, v.Address, bond)
			db.AddBalance(types.BondAddress, uint256.MustFromBig(bond), tracing.BalanceIncreaseGenesisBalance)
		}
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
