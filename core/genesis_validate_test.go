package core

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func u64(v uint64) *uint64 { return &v }

func hexBig(b *big.Int) *math.HexOrDecimal256 { return (*math.HexOrDecimal256)(b) }

// TestGenesisValidateRewards: reward parameters that could wrap a uint256
// balance, burn other validators' bonds or overflow epoch arithmetic are
// rejected when the genesis is loaded (pqnode) or written (pqwallet).
func TestGenesisValidateRewards(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	pow := func(n uint) *big.Int { return new(big.Int).Lsh(big.NewInt(1), n) }
	cases := []struct {
		name string
		p    RewardParams
		err  string // "" = valid
	}{
		{"defaults", RewardParams{}, ""},
		{"share+bonus = 100%", RewardParams{ProposerShareBps: u64(9000), ProposerBonusBps: u64(1000)}, ""},
		{"share+bonus > 100%", RewardParams{ProposerShareBps: u64(9000), ProposerBonusBps: u64(1001)}, "proposerShareBps"},
		{"share overflow", RewardParams{ProposerShareBps: u64(^uint64(0))}, "proposerShareBps"},
		{"slash > 100%", RewardParams{SlashBps: u64(10001)}, "slashBps"},
		{"participation > 100%", RewardParams{MinParticipationBps: u64(10001)}, "minParticipationBps"},
		{"inactive > 100%", RewardParams{InactiveBps: u64(20000)}, "inactiveBps"},
		{"jail wraps", RewardParams{JailEpochs: u64(^uint64(0))}, "jailEpochs"},
		{"evidence age", RewardParams{EvidenceMaxAgeEpochs: u64(maxEpochCount + 1)}, "evidenceMaxAgeEpochs"},
		{"negative bond", RewardParams{ValidatorBond: hexBig(big.NewInt(-5))}, "negative"},
		{"negative reward", RewardParams{EpochReward: hexBig(big.NewInt(-1))}, "negative"},
		{"huge bond", RewardParams{ValidatorBond: hexBig(pow(255))}, "validatorBond"},
		{"huge reward", RewardParams{EpochReward: hexBig(pow(128))}, "epochReward"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := testGenesis(val)
			p := c.p
			g.Rewards = &p
			err := g.Validate()
			if c.err == "" {
				if err != nil {
					t.Fatalf("valid params rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("got %v, want error mentioning %q", err, c.err)
			}
		})
	}
}

// TestGenesisValidateSupply: allocations plus one bond per validator must
// stay far below 2^256, so minting them can never wrap a balance.
func TestGenesisValidateSupply(t *testing.T) {
	val := seedKey(t, pq.AlgSLHDSASHAKE128f, 1)
	g := testGenesis(val)
	g.Alloc[common.HexToAddress("0x01")] = GenesisAccount{Balance: hexBig(new(big.Int).Lsh(big.NewInt(1), 199))}
	g.Alloc[common.HexToAddress("0x02")] = GenesisAccount{Balance: hexBig(new(big.Int).Lsh(big.NewInt(1), 199))}
	if err := g.Validate(); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("oversized allocations accepted: %v", err)
	}
	g = testGenesis(val)
	g.Alloc[common.HexToAddress("0x01")] = GenesisAccount{Balance: hexBig(big.NewInt(-1))}
	if err := g.Validate(); err == nil {
		t.Fatal("negative allocation accepted")
	}
}

// TestSystemTransferNeverWraps: move/burn larger than the source balance
// move only what is there instead of wrapping the source to ~2^256.
func TestSystemTransferNeverWraps(t *testing.T) {
	sdb, err := state.New(common.Hash{}, state.NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil), nil))
	if err != nil {
		t.Fatal(err)
	}
	from, to := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	sdb.AddBalance(from, uint256.NewInt(100), tracing.BalanceChangeUnspecified)
	move(sdb, from, to, big.NewInt(250))
	if got := sdb.GetBalance(from); !got.IsZero() {
		t.Fatalf("source balance %s, want 0", got)
	}
	if got := sdb.GetBalance(to); got.Uint64() != 100 {
		t.Fatalf("destination got %s, want 100", got)
	}
	sdb.AddBalance(from, uint256.NewInt(7), tracing.BalanceChangeUnspecified)
	burn(sdb, from, new(big.Int).Lsh(big.NewInt(1), 300)) // > 2^256: must not panic
	if got := sdb.GetBalance(from); !got.IsZero() {
		t.Fatalf("after burn %s, want 0", got)
	}
}
