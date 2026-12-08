package consensus

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// stop cancels the node's engine and waits until its run loop has returned.
func (n *testNode) stop() {
	n.mu.Lock()
	e, cancel := n.engine, n.cancel
	n.engine = nil
	n.mu.Unlock()
	if e == nil {
		return
	}
	cancel()
	<-e.stopped
}

// restart starts a fresh engine (empty consensus state) on the same chain,
// with the signer reloaded from its persisted sign state, like a process
// restart.
func (n *testNode) restart(t *testing.T) {
	t.Helper()
	s, err := NewSigner(n.key, n.chain.Config().ChainID, n.signPath)
	if err != nil {
		t.Fatal(err)
	}
	e := n.newEngine(s)
	ctx, cancel := context.WithCancel(context.Background())
	n.mu.Lock()
	n.engine, n.cancel = e, cancel
	n.mu.Unlock()
	go e.Run(ctx)
}

func TestSignerPersistedVote(t *testing.T) {
	k := seedKey(t, 1)
	cid := big.NewInt(7)
	path := filepath.Join(t.TempDir(), "signstate.json")
	s, _ := NewSigner(k, cid, path)
	b := common.Hash{0xbb}
	if _, err := s.SignVote(types.Prevote, 10, 2, b); err != nil {
		t.Fatal(err)
	}
	s2, err := NewSigner(k, cid, path) // restart
	if err != nil {
		t.Fatal(err)
	}
	// The engine now wants nil: refused, but the persisted vote is available.
	if _, err := s2.SignVote(types.Prevote, 10, 2, common.Hash{}); err == nil {
		t.Fatal("conflicting prevote allowed")
	}
	v := s2.PersistedVote(types.Prevote, 10, 2)
	if v == nil || v.BlockHash != b || v.Validator != k.Address() || v.Type != types.Prevote || v.Height != 10 || v.Round != 2 {
		t.Fatalf("persisted vote = %+v", v)
	}
	if !pq.Verify(k.Public(), types.DomainVote, types.VoteSignBytes(cid, types.Prevote, 10, 2, b), v.Sig) {
		t.Fatal("persisted vote signature does not verify")
	}
	for _, c := range []struct {
		t    types.VoteType
		h, r uint64
	}{{types.Precommit, 10, 2}, {types.Prevote, 10, 1}, {types.Prevote, 10, 3}, {types.Prevote, 11, 2}} {
		if v := s2.PersistedVote(c.t, c.h, c.r); v != nil {
			t.Fatalf("PersistedVote(%v, %d, %d) = %+v, want nil", c.t, c.h, c.r, v)
		}
	}
	// A persisted proposal is not a vote.
	p := &types.Proposal{Height: 11, Round: 0, Block: types.NewBlock(&types.Header{Number: 11}, nil)}
	if err := s2.SignProposal(p); err != nil {
		t.Fatal(err)
	}
	if v := s2.PersistedVote(types.Prevote, 11, 0); v != nil {
		t.Fatalf("vote rebuilt from a proposal: %+v", v)
	}
}

// seedSignState writes the sign state a validator would have persisted after
// signing vote (t, height, round, hash) just before being stopped.
func seedSignState(t *testing.T, k *pq.PrivateKey, vt types.VoteType, height, round uint64, h common.Hash) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signstate.json")
	s, err := NewSigner(k, big.NewInt(99), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignVote(vt, height, round, h); err != nil {
		t.Fatal(err)
	}
	return path
}

// The whole network restarts mid-height with sign states persisted before
// the stop. The proposer cannot re-sign its proposal, and each validator's
// new choice can conflict with what it signed before. This is the devnet7
// halt of 2026-12-09: 3 of 7 had prevoted a block and 4 had prevoted nil.
// The refused validators sent nothing, only 4 prevotes arrived (quorum 5),
// the prevote timeout was never armed and the height stalled forever.
func TestBFTResumesAfterRestartWithPersistedVotes(t *testing.T) {
	x := common.Hash{0x55} // a block the restarted engines never see again
	type seed struct {
		vt    types.VoteType
		round uint64
		hash  common.Hash
	}
	cases := []struct {
		name  string
		seeds []seed
	}{
		// 2 of 4 refused at the prevote of round 0, 2 re-send nil (quorum 3).
		{"mixed prevotes", []seed{{types.Prevote, 0, x}, {types.Prevote, 0, x}, {types.Prevote, 0, common.Hash{}}, {types.Prevote, 0, common.Hash{}}}},
		// Everyone already precommitted: every prevote of round 0 is refused,
		// so no prevote arrives at all.
		{"all precommitted", []seed{{types.Precommit, 0, x}, {types.Precommit, 0, x}, {types.Precommit, 0, x}, {types.Precommit, 0, x}}},
		// Everyone signed in a later round: rounds 0 and 1 have no votes at
		// all and may only advance by the validators' own timeouts.
		{"later round", []seed{{types.Prevote, 2, x}, {types.Prevote, 2, x}, {types.Prevote, 2, x}, {types.Precommit, 1, x}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
			var paths []string
			for i, s := range c.seeds {
				paths = append(paths, seedSignState(t, keys[i], s.vt, 1, s.round, s.hash))
			}
			nodes := startNetWith(t, keys, []bool{true, true, true, true}, common.Address{1}, paths)
			waitHeight(t, nodes, 3, 60*time.Second)
			assertSameChain(t, nodes, 3)
			// Height 1 needed a round change: round 0 was unusable.
			if c := nodes[0].chain.GetCommitCert(1); c != nil && c.Round == 0 {
				t.Fatalf("height 1 committed in round 0, sign state seed had no effect")
			}
		})
	}
}

// Kill and restart validators mid-height, repeatedly, including all of them
// at once while they are between prevote and precommit; the chain must keep
// committing on one fork.
func TestBFTKillRestartMidHeight(t *testing.T) {
	keys := []*pq.PrivateKey{seedKey(t, 1), seedKey(t, 2), seedKey(t, 3), seedKey(t, 4)}
	nodes := startNet(t, keys, []bool{true, true, true, true}, common.Address{1})
	// The bus has no block sync (real nodes have P2P sync): a validator that
	// was down while the others committed would wait forever for messages of
	// a finished height. Copy committed blocks to laggards, as sync would.
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			for _, src := range nodes {
				for _, dst := range nodes {
					next := dst.chain.CurrentBlock().Number() + 1
					if src.chain.CurrentBlock().Number() < next {
						continue
					}
					if b, c := src.chain.GetBlockByNumber(next), src.chain.GetCommitCert(next); b != nil && c != nil {
						dst.chain.InsertBlock(b, c)
					}
				}
			}
		}
	}()
	waitHeight(t, nodes, 2, 30*time.Second)

	// waitVoting waits until some validator has voted in the current height.
	waitVoting := func() {
		deadline := time.Now().Add(20 * time.Second * timeScale)
		for time.Now().Before(deadline) {
			for _, n := range nodes {
				if e := n.eng(); e != nil {
					if st := e.Status(); st.Step == "prevote" || st.Step == "precommit" {
						return
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("no validator reached the prevote step")
	}
	for i, restart := range [][]int{{0, 1, 2, 3}, {1, 2}, {0, 1, 2, 3}, {3}, {0, 1, 2, 3}} {
		waitVoting()
		for _, j := range restart {
			nodes[j].stop()
		}
		time.Sleep(200 * time.Millisecond)
		for _, j := range restart {
			nodes[j].restart(t)
		}
		h := nodes[0].chain.CurrentBlock().Number()
		for _, n := range nodes[1:] {
			if b := n.chain.CurrentBlock().Number(); b > h {
				h = b
			}
		}
		t.Logf("restart %d: validators %v at head %d", i, restart, h)
		waitHeight(t, nodes, h+2, 60*time.Second)
	}
	head := nodes[0].chain.CurrentBlock().Number()
	for _, n := range nodes[1:] {
		if b := n.chain.CurrentBlock().Number(); b < head {
			head = b
		}
	}
	assertSameChain(t, nodes, head)
}

// The prevote must survive the precommit that follows it: a validator that
// restarts after precommitting has to be able to re-send both.
func TestSignerKeepsRecentVotesOfHeight(t *testing.T) {
	k := seedKey(t, 1)
	cid := big.NewInt(7)
	path := filepath.Join(t.TempDir(), "signstate.json")
	s, _ := NewSigner(k, cid, path)
	b := common.Hash{0xbb}
	for r := uint64(0); r < 3; r++ {
		if _, err := s.SignVote(types.Prevote, 10, r, b); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SignVote(types.Precommit, 10, r, common.Hash{}); err != nil {
			t.Fatal(err)
		}
	}
	s2, _ := NewSigner(k, cid, path)
	got := s2.PersistedVotes(10)
	if len(got) != maxKeptVotes {
		t.Fatalf("kept %d votes, want %d", len(got), maxKeptVotes)
	}
	if v := s2.PersistedVote(types.Prevote, 10, 2); v == nil || v.BlockHash != b {
		t.Fatalf("prevote of the last round lost: %+v", v)
	}
	if v := s2.PersistedVote(types.Precommit, 10, 1); v == nil || v.BlockHash != (common.Hash{}) {
		t.Fatalf("precommit of the previous round lost: %+v", v)
	}
	if v := s2.PersistedVote(types.Prevote, 10, 0); v != nil {
		t.Fatal("kept more than maxKeptVotes")
	}
	for _, v := range got {
		if !pq.Verify(k.Public(), types.DomainVote, types.VoteSignBytes(cid, v.Type, v.Height, v.Round, v.BlockHash), v.Sig) {
			t.Fatalf("persisted %v round %d does not verify", v.Type, v.Round)
		}
	}
	// A new height starts with an empty list.
	if _, err := s2.SignVote(types.Prevote, 11, 0, b); err != nil {
		t.Fatal(err)
	}
	if n := len(s2.PersistedVotes(11)); n != 1 {
		t.Fatalf("height 11 keeps %d votes, want 1", n)
	}
	if s2.PersistedVotes(10) != nil {
		t.Fatal("votes of an older height returned")
	}
}
