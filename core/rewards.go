package core

// Validator incentives (M6).
//
//   - Every fee goes to the fee pool (the EVM coinbase is FeePoolAddress).
//   - Per block, the proposer takes ProposerShareBps of that block's fees plus
//     ProposerBonusBps scaled by how many parent precommits it included.
//   - Each block's header carries a bitmap of the parent's commit signers;
//     these count as participation for the epoch.
//   - At the epoch's last block the pool (+ EpochReward, minted) is split:
//     each validator's maximum share is pool/N, paid in proportion to its
//     participation; below MinParticipationBps or while jailed the share is
//     forfeited. Unpaid shares are BURNED, never redistributed, so a proposer
//     gains nothing by leaving other validators' signatures out.
//   - Bonds: minted at genesis or deposited with a validator-add change;
//     released one full epoch after the validator leaves the set.
//   - Double-sign evidence (two conflicting signed votes) burns SlashBps of the
//     bond and jails the validator (no rewards) for JailEpochs epochs.
//
// All bookkeeping is ordinary state of system accounts, so the state root
// commits to it and every node computes the same result.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core/types"
)

func u64b(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func slot(tag string, parts ...[]byte) common.Hash {
	return crypto.Keccak256Hash(append([][]byte{[]byte(tag)}, parts...)...)
}

func bondKey(a common.Address) common.Hash           { return slot("bond", a[:]) }
func jailKey(a common.Address) common.Hash           { return slot("jailedUntil", a[:]) }
func partKey(e uint64, a common.Address) common.Hash { return slot("participation", u64b(e), a[:]) }
func blocksKey(e uint64) common.Hash                 { return slot("blocks", u64b(e)) }
func lastRewardKey(a common.Address) common.Hash     { return slot("lastReward", a[:]) }
func inactiveKey(a common.Address) common.Hash       { return slot("inactiveEpoch", a[:]) }
func burnedKey() common.Hash                         { return slot("burnedTotal") }
func evidenceKey(v *types.Vote) common.Hash {
	return slot("evidence", v.Validator[:], u64b(v.Height), u64b(v.Round), []byte{byte(v.Type)})
}

func getNum(db *state.StateDB, acct common.Address, k common.Hash) *big.Int {
	v := db.GetState(acct, k)
	return new(big.Int).SetBytes(v[:])
}

func setNum(db *state.StateDB, acct common.Address, k common.Hash, v *big.Int) {
	db.SetState(acct, k, common.BigToHash(v))
}

func addBond(db *state.StateDB, a common.Address, amt *big.Int) {
	setNum(db, types.BondAddress, bondKey(a), new(big.Int).Add(getNum(db, types.BondAddress, bondKey(a)), amt))
}

// capAt limits amt to from's balance. geth's SubBalance does not check for
// underflow, so a system transfer larger than the source balance would wrap
// it to ~2^256. Genesis validation keeps parameters in range; this is the
// second line of defence, and it is deterministic, so all nodes agree.
func capAt(db *state.StateDB, from common.Address, amt *big.Int) *uint256.Int {
	bal := db.GetBalance(from)
	u, overflow := uint256.FromBig(amt)
	if overflow || u.Cmp(bal) > 0 {
		return bal.Clone()
	}
	return u
}

func move(db *state.StateDB, from, to common.Address, amt *big.Int) {
	if amt.Sign() <= 0 {
		return
	}
	u := capAt(db, from, amt)
	db.SubBalance(from, u, tracing.BalanceChangeTransfer)
	db.AddBalance(to, u, tracing.BalanceChangeTransfer)
}

func burn(db *state.StateDB, from common.Address, amt *big.Int) {
	if amt.Sign() <= 0 {
		return
	}
	u := capAt(db, from, amt)
	db.SubBalance(from, u, tracing.BalanceChangeUnspecified)
	setNum(db, types.RewardsAddress, burnedKey(), new(big.Int).Add(getNum(db, types.RewardsAddress, burnedKey()), u.ToBig()))
}

func bps(x *big.Int, b uint64) *big.Int {
	return new(big.Int).Div(new(big.Int).Mul(x, new(big.Int).SetUint64(b)), big.NewInt(10000))
}

// finalizeBlock runs after the block's transactions: credit participation,
// pay the proposer's cut of this block's fees and, at an epoch end, settle.
// feesBefore is the fee pool balance before the first transaction.
func finalizeBlock(ctx *BlockContext, db *state.StateDB, h *types.Header, feesBefore *big.Int) error {
	cfg := ctx.Cfg.Rewards
	// 1. Participation from the parent's commit signers.
	signers, parentSize := 0, 0
	if h.Number > 1 {
		ps, err := ctx.ValsetOfEpoch(ctx.Cfg.EpochOf(h.Number - 1))
		if err != nil {
			return err
		}
		parentSize = ps.Size()
		for i, v := range ps.Validators {
			if types.BitSet(h.ParentSigners, i) {
				signers++
				k := partKey(ctx.Epoch, v.Address)
				setNum(db, types.RewardsAddress, k, new(big.Int).Add(getNum(db, types.RewardsAddress, k), big.NewInt(1)))
			}
		}
		k := blocksKey(ctx.Epoch)
		setNum(db, types.RewardsAddress, k, new(big.Int).Add(getNum(db, types.RewardsAddress, k), big.NewInt(1)))
	}
	// 2. Proposer's cut of this block's fees.
	fees := new(big.Int).Sub(db.GetBalance(types.FeePoolAddress).ToBig(), feesBefore)
	if fees.Sign() > 0 {
		cut := bps(fees, cfg.ProposerShareBps)
		if parentSize > 0 {
			bonus := bps(fees, cfg.ProposerBonusBps)
			cut.Add(cut, new(big.Int).Div(new(big.Int).Mul(bonus, big.NewInt(int64(signers))), big.NewInt(int64(parentSize))))
		}
		move(db, types.FeePoolAddress, h.Proposer, cut)
	}
	// 3. Epoch settlement.
	if ctx.Cfg.IsEpochEnd(h.Number) {
		return settleEpoch(ctx, db)
	}
	return nil
}

func settleEpoch(ctx *BlockContext, db *state.StateDB) error {
	cfg := ctx.Cfg.Rewards
	e := ctx.Epoch
	if cfg.EpochReward.Sign() > 0 {
		db.AddBalance(types.FeePoolAddress, uint256.MustFromBig(cfg.EpochReward), tracing.BalanceIncreaseRewardMineBlock)
	}
	pool := db.GetBalance(types.FeePoolAddress).ToBig()
	blocks := getNum(db, types.RewardsAddress, blocksKey(e))
	n := big.NewInt(int64(ctx.Valset.Size()))
	maxShare := new(big.Int).Div(pool, n)
	for _, v := range ctx.Valset.Validators {
		c := getNum(db, types.RewardsAddress, partKey(e, v.Address))
		pay := new(big.Int)
		jailed := getNum(db, types.RewardsAddress, jailKey(v.Address)).Uint64() >= e+1 // stored as last jailed epoch + 1
		if blocks.Sign() > 0 && !jailed {
			// participation >= MinParticipationBps?
			lhs := new(big.Int).Mul(c, big.NewInt(10000))
			rhs := new(big.Int).Mul(blocks, new(big.Int).SetUint64(cfg.MinParticipationBps))
			if lhs.Cmp(rhs) >= 0 {
				pay = new(big.Int).Div(new(big.Int).Mul(maxShare, c), blocks)
			}
			if lhs.Cmp(new(big.Int).Mul(blocks, new(big.Int).SetUint64(cfg.InactiveBps))) < 0 {
				setNum(db, types.RewardsAddress, inactiveKey(v.Address), new(big.Int).SetUint64(e+1))
			}
		}
		move(db, types.FeePoolAddress, v.Address, pay)
		setNum(db, types.RewardsAddress, lastRewardKey(v.Address), pay)
	}
	// Forfeited shares and rounding dust are burned, not redistributed.
	burn(db, types.FeePoolAddress, db.GetBalance(types.FeePoolAddress).ToBig())

	return releaseBonds(ctx, db)
}

// Bond release schedule. A removed validator's bond is paid back only after
// double-sign evidence about its last active epoch can no longer be
// submitted (EvidenceMaxAgeEpochs); before, bonds were released one epoch
// after leaving while evidence stayed valid for two, so a validator could
// leave and escape slashing. A validator removed before it ever became
// active (added and removed in the same epoch) signed nothing and gets its
// bond back at the end of that epoch; before, such a bond was never released.
//
// Storage (RewardsAddress): releaseAt[addr] = epoch+1 (0 = not scheduled);
// per epoch a list releaseN[e], releaseItem[e][i] of addresses to release at
// the end of epoch e.
func releaseAtKey(a common.Address) common.Hash { return slot("releaseAt", a[:]) }
func releaseNKey(e uint64) common.Hash          { return slot("releaseN", u64b(e)) }
func releaseItemKey(e, i uint64) common.Hash    { return slot("releaseItem", u64b(e), u64b(i)) }

// scheduleBondRelease runs when a removal of addr is accepted in ctx.Epoch.
func scheduleBondRelease(ctx *BlockContext, db *state.StateDB, addr common.Address) {
	at := ctx.Epoch // never active: nothing it signed can be evidence
	if ctx.Valset.Contains(addr) {
		// Active through ctx.Epoch; evidence about that epoch is accepted
		// until ctx.Epoch + EvidenceMaxAgeEpochs.
		at = ctx.Epoch + ctx.Cfg.Rewards.EvidenceMaxAgeEpochs
	}
	if prev := getNum(db, types.RewardsAddress, releaseAtKey(addr)).Uint64(); prev > at+1 {
		at = prev - 1 // an earlier tenure still needs the longer wait
	}
	setNum(db, types.RewardsAddress, releaseAtKey(addr), new(big.Int).SetUint64(at+1))
	n := getNum(db, types.RewardsAddress, releaseNKey(at)).Uint64()
	db.SetState(types.RewardsAddress, releaseItemKey(at, n), common.BytesToHash(addr[:]))
	setNum(db, types.RewardsAddress, releaseNKey(at), new(big.Int).SetUint64(n+1))
}

// releaseBonds pays back the bonds scheduled for the end of ctx.Epoch.
func releaseBonds(ctx *BlockContext, db *state.StateDB) error {
	e := ctx.Epoch
	n := getNum(db, types.RewardsAddress, releaseNKey(e)).Uint64()
	if n == 0 {
		return nil
	}
	next, err := ctx.Valset.Apply(ctx.Pending) // the set of epoch e+1
	if err != nil {
		return err
	}
	for i := uint64(0); i < n; i++ {
		addr := common.BytesToAddress(db.GetState(types.RewardsAddress, releaseItemKey(e, i)).Bytes())
		if getNum(db, types.RewardsAddress, releaseAtKey(addr)).Uint64() != e+1 {
			continue // rescheduled to a later epoch, or already released
		}
		setNum(db, types.RewardsAddress, releaseAtKey(addr), new(big.Int))
		if next.Contains(addr) {
			continue // re-added: the bond backs the new tenure
		}
		b := getNum(db, types.BondAddress, bondKey(addr))
		move(db, types.BondAddress, addr, b)
		setNum(db, types.BondAddress, bondKey(addr), new(big.Int))
	}
	return nil
}

// applyEvidence verifies double-sign evidence and slashes the offender.
func applyEvidence(ctx *BlockContext, db *state.StateDB, h *types.Header, ev *types.DoubleSignEvidence) error {
	a, b := &ev.A, &ev.B
	if a.Validator != b.Validator || a.Type != b.Type || a.Height != b.Height || a.Round != b.Round {
		return errors.New("evidence votes are not for the same validator/type/height/round")
	}
	if a.BlockHash == b.BlockHash {
		return errors.New("evidence votes are not conflicting")
	}
	if a.Height >= h.Number {
		return errors.New("evidence is for a future height")
	}
	evEpoch := ctx.Cfg.EpochOf(a.Height)
	if ctx.Epoch-evEpoch > ctx.Cfg.Rewards.EvidenceMaxAgeEpochs {
		return errors.New("evidence too old")
	}
	vs, err := ctx.ValsetOfEpoch(evEpoch)
	if err != nil {
		return err
	}
	if err := vs.VerifyVote(ctx.Cfg.ChainID, a); err != nil {
		return fmt.Errorf("evidence vote A: %w", err)
	}
	if err := vs.VerifyVote(ctx.Cfg.ChainID, b); err != nil {
		return fmt.Errorf("evidence vote B: %w", err)
	}
	k := evidenceKey(a)
	if db.GetState(types.EvidenceAddress, k) != (common.Hash{}) {
		return errors.New("evidence already processed")
	}
	db.SetState(types.EvidenceAddress, k, common.BigToHash(big.NewInt(1)))
	bond := getNum(db, types.BondAddress, bondKey(a.Validator))
	slash := bps(bond, ctx.Cfg.Rewards.SlashBps)
	burn(db, types.BondAddress, slash)
	setNum(db, types.BondAddress, bondKey(a.Validator), new(big.Int).Sub(bond, slash))
	// Jailed through epoch ctx.Epoch+JailEpochs (stored +1 so 0 means "never").
	setNum(db, types.RewardsAddress, jailKey(a.Validator), new(big.Int).SetUint64(ctx.Epoch+ctx.Cfg.Rewards.JailEpochs+1))
	return nil
}

// ValidatorStatus is the incentive state of one validator (for RPC).
type ValidatorStatus struct {
	Address         common.Address `json:"address"`
	Bond            *big.Int       `json:"bond"`
	JailedThrough   *uint64        `json:"jailedThroughEpoch"` // nil = not jailed now
	Participation   uint64         `json:"participationThisEpoch"`
	BlocksInEpoch   uint64         `json:"blocksCountedThisEpoch"`
	LastReward      *big.Int       `json:"lastEpochReward"`
	InactiveInEpoch *uint64        `json:"flaggedInactiveInEpoch"` // nil = never flagged
}

// ValidatorStatuses reads the incentive state of the current validator set.
func (bc *BlockChain) ValidatorStatuses() ([]ValidatorStatus, *big.Int, *big.Int, error) {
	st, err := bc.State()
	if err != nil {
		return nil, nil, nil, err
	}
	next := bc.CurrentBlock().Number() + 1
	e := bc.cfg.EpochOf(next)
	vs := bc.CurrentValidators()
	var out []ValidatorStatus
	for _, v := range vs.Validators {
		var jailed, inactive *uint64
		if j := getNum(st, types.RewardsAddress, jailKey(v.Address)).Uint64(); j >= e+1 {
			x := j - 1
			jailed = &x
		}
		if in := getNum(st, types.RewardsAddress, inactiveKey(v.Address)).Uint64(); in > 0 {
			x := in - 1
			inactive = &x
		}
		out = append(out, ValidatorStatus{
			Address: v.Address, Bond: getNum(st, types.BondAddress, bondKey(v.Address)), JailedThrough: jailed,
			Participation: getNum(st, types.RewardsAddress, partKey(e, v.Address)).Uint64(),
			BlocksInEpoch: getNum(st, types.RewardsAddress, blocksKey(e)).Uint64(),
			LastReward:    getNum(st, types.RewardsAddress, lastRewardKey(v.Address)), InactiveInEpoch: inactive,
		})
	}
	return out, st.GetBalance(types.FeePoolAddress).ToBig(), getNum(st, types.RewardsAddress, burnedKey()), nil
}
