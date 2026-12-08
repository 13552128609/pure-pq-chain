package consensus

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// intakeEngine returns an engine (not running) positioned at height 1,
// round 0, and the validator keys of its chain.
func intakeEngine(t *testing.T) (*Engine, *core.BlockChain, []*pq.PrivateKey) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	db, _ := core.OpenDatabase("")
	chain, err := core.NewBlockChain(db, genesisFor(keys, common.Address{1}))
	if err != nil {
		t.Fatal(err)
	}
	e := New(Config{Chain: chain})
	e.curHeight.Store(1)
	e.curRound.Store(0)
	return e, chain, keys
}

func signerFor(t *testing.T, chain *core.BlockChain, keys []*pq.PrivateKey, addr common.Address) *Signer {
	for _, k := range keys {
		if k.Address() == addr {
			s, err := NewSigner(k, chain.Config().ChainID, filepath.Join(t.TempDir(), "signstate.json"))
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	}
	t.Fatalf("no key for %s", addr)
	return nil
}

func seenCount(e *Engine) int {
	n := 0
	e.seen.Range(func(_, _ interface{}) bool { n++; return true })
	return n
}

// A forged copy of a proposal (same height/round/block, bad signature) must
// not shadow the genuine proposal: deduplication happens only after the
// signature verified.
func TestForgedProposalCopyDoesNotShadow(t *testing.T) {
	e, chain, keys := intakeEngine(t)
	vs, _ := chain.ValidatorSetAt(1)
	proposer := vs.Proposer(1, 0)
	s := signerFor(t, chain, keys, proposer)
	res, err := chain.BuildBlock(uint64(time.Now().Unix()), nil, s.Key())
	if err != nil {
		t.Fatal(err)
	}
	p := &types.Proposal{Height: 1, Round: 0, Block: res.Block}
	if err := s.SignProposal(p); err != nil {
		t.Fatal(err)
	}
	forged := *p
	forged.Sig = append([]byte{}, p.Sig...)
	forged.Sig[100] ^= 1
	if err := e.AddProposal(&forged); err == nil {
		t.Fatal("forged proposal accepted")
	}
	if err := e.AddProposal(p); err != nil {
		t.Fatalf("genuine proposal rejected after forged copy: %v", err)
	}
	if len(e.events) != 1 {
		t.Fatalf("%d events queued, want the genuine proposal", len(e.events))
	}
	// A second genuine delivery is a duplicate.
	if err := e.AddProposal(p); err != nil || len(e.events) != 1 {
		t.Fatalf("duplicate: err %v, %d events", err, len(e.events))
	}
}

// Messages outside the height/round window are ignored before any signature
// check: not queued, not remembered, and reported as ErrConsensusIgnored so
// the network layer neither relays them nor drops the sender.
func TestConsensusWindow(t *testing.T) {
	e, chain, keys := intakeEngine(t)
	// Sign directly with the key: the Signer's double-sign guard would
	// (rightly) refuse these out-of-order votes.
	vote := func(h, r uint64, typ types.VoteType) *types.Vote {
		v := &types.Vote{Type: typ, Height: h, Round: r, BlockHash: common.Hash{1}, Validator: keys[0].Address()}
		sig, err := keys[0].Sign(types.DomainVote, types.VoteSignBytes(chain.Config().ChainID, typ, h, r, v.BlockHash))
		if err != nil {
			t.Fatal(err)
		}
		v.Sig = sig
		return v
	}
	for _, c := range []struct {
		name string
		v    *types.Vote
		in   bool
	}{
		{"current height", vote(1, 0, types.Prevote), true},
		{"round at window edge", vote(1, MaxRoundsAhead, types.Prevote), true},
		{"round beyond window", vote(1, MaxRoundsAhead+1, types.Prevote), false},
		{"next height", vote(2, 0, types.Prevote), true},
		{"next height, far round", vote(2, MaxRoundsAhead+1, types.Prevote), false},
		{"two heights ahead", vote(3, 0, types.Prevote), false},
		{"far future", vote(1_000_000, 0, types.Precommit), false},
	} {
		before := len(e.events)
		err := e.AddVote(c.v)
		if c.in {
			if err != nil || len(e.events) != before+1 {
				t.Fatalf("%s: err %v, queued %d", c.name, err, len(e.events)-before)
			}
			continue
		}
		if !errors.Is(err, types.ErrConsensusIgnored) || len(e.events) != before {
			t.Fatalf("%s: err %v, queued %d; want ignored", c.name, err, len(e.events)-before)
		}
	}
	// Invalid votes are rejected and never remembered.
	bad := vote(1, 1, types.Prevote)
	bad.Sig = append([]byte{}, bad.Sig...)
	bad.Sig[7] ^= 1
	n := seenCount(e)
	if err := e.AddVote(bad); err == nil {
		t.Fatal("bad vote accepted")
	}
	if seenCount(e) != n {
		t.Fatal("rejected vote was added to the seen set")
	}
	// A proposal far ahead is ignored without verification.
	far := &types.Proposal{Height: 50, Round: 0, Block: types.NewBlock(&types.Header{Number: 50}, nil)}
	if err := e.AddProposal(far); !errors.Is(err, types.ErrConsensusIgnored) {
		t.Fatalf("far proposal: %v", err)
	}
}

// A freshly created engine (attached to P2P before Run) already accepts
// messages for the next height instead of ignoring everything.
func TestNewEngineAcceptsNextHeight(t *testing.T) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	db, _ := core.OpenDatabase("")
	chain, err := core.NewBlockChain(db, genesisFor(keys, common.Address{1}))
	if err != nil {
		t.Fatal(err)
	}
	e := New(Config{Chain: chain})
	if !e.inWindow(1, 0, false) {
		t.Fatal("new engine ignores the next height before Run")
	}
	if e.inWindow(3, 0, false) {
		t.Fatal("window too wide")
	}
}
