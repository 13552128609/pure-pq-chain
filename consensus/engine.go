package consensus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/txpool"
)

// Config tunes the engine.
type Config struct {
	Chain     *core.BlockChain
	Pool      *txpool.Pool
	Signer    *Signer
	Broadcast func(msg interface{}) // *types.Proposal or *types.Vote, to other validators
	Logger    *slog.Logger

	TimeoutPropose time.Duration // base wait for a proposal (default 3s)
	TimeoutVote    time.Duration // base wait after seeing 2/3 of any votes (default 1s)
	TimeoutDelta   time.Duration // added per round (default 1s)
	Rebroadcast    time.Duration // re-send own messages of the current height (default 2s)
	// CommitGrace is the minimum wait between committing a block and starting
	// the next height (like Tendermint's timeout_commit), so precommits that
	// arrive just after the commit still reach the head certificate and the
	// next proposer's ParentSigners bitmap (reward participation). Default 500ms.
	CommitGrace time.Duration
}

// Engine runs Tendermint consensus for one validator.
//
// Per height:  Propose -> Prevote -> Precommit -> Commit, with round changes
// on timeouts. Safety comes from the lock rule (a validator that precommitted
// B only prevotes B in later rounds unless it sees a newer polka) and from
// quorum intersection (two quorums of 2f+1 out of 3f+1 share an honest node).
type Engine struct {
	cfg      Config
	chain    *core.BlockChain
	log      *slog.Logger
	events   chan interface{} // network messages (may drop under overload)
	timeouts chan interface{} // timers and start events (never dropped)
	stopped  chan struct{}    // closed when Run returns; pending timers then give up
	seen     sync.Map         // hash of a VERIFIED message -> struct{}: skip duplicates

	// curHeight/curRound mirror height/round for the network goroutines
	// (AddProposal/AddVote) to filter messages without touching loop state.
	curHeight, curRound atomic.Uint64

	// height state (owned by the run loop)
	height      uint64
	round       uint64
	step        Step
	started     bool // round 0 began (block period elapsed)
	valset      *core.ValidatorSet
	lockedRound int64
	lockedBlock *types.Block
	validRound  int64
	validBlock  *types.Block
	proposals   map[uint64]*types.Proposal
	validity    map[common.Hash]error
	prevotes    map[uint64]*voteSet
	precommits  map[uint64]*voteSet
	fired       map[string]bool // one-shot upon-rules / timeouts per round
	mine        []interface{}   // own messages this height, for rebroadcast
	future      []interface{}   // messages for height+1

	statusMu sync.Mutex
	status   Status
}

// Status is a snapshot for RPC/logging.
type Status struct {
	Height uint64 `json:"height"`
	Round  uint64 `json:"round"`
	Step   string `json:"step"`
	Locked bool   `json:"locked"`
}

type proposalEvent struct{ p *types.Proposal }
type voteEvent struct{ v *types.Vote }
type headEvent struct{}
type startEvent struct{ height uint64 }
type timeoutEvent struct {
	height, round uint64
	step          Step
}

func New(cfg Config) *Engine {
	if cfg.TimeoutPropose == 0 {
		cfg.TimeoutPropose = 3 * time.Second
	}
	if cfg.TimeoutVote == 0 {
		cfg.TimeoutVote = time.Second
	}
	if cfg.TimeoutDelta == 0 {
		cfg.TimeoutDelta = time.Second
	}
	if cfg.Rebroadcast == 0 {
		cfg.Rebroadcast = 2 * time.Second
	}
	if cfg.CommitGrace == 0 {
		cfg.CommitGrace = 500 * time.Millisecond
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Broadcast == nil {
		cfg.Broadcast = func(interface{}) {}
	}
	e := &Engine{cfg: cfg, chain: cfg.Chain, log: cfg.Logger,
		events: make(chan interface{}, 4096), timeouts: make(chan interface{}, 64), stopped: make(chan struct{})}
	// Accept messages for the next height right away, before Run enters it:
	// with the window at 0 everything arriving between attaching the engine
	// and Run would be ignored.
	if cfg.Chain != nil {
		e.curHeight.Store(cfg.Chain.CurrentBlock().Number() + 1)
	}
	return e
}

// Status returns the current consensus position.
func (e *Engine) Status() Status {
	e.statusMu.Lock()
	defer e.statusMu.Unlock()
	return e.status
}

// MaxRoundsAhead bounds how far beyond the current round a message may be.
// Rounds only advance by timeouts or by f+1 validators moving ahead, so honest
// traffic never needs more; the bound keeps per-round state (proposals of up
// to 4 MB, vote sets, round-skip scans) small.
const MaxRoundsAhead = 8

// inWindow reports whether a message for (h, r) can matter now: the current
// height (rounds up to MaxRoundsAhead ahead), the next height (its first
// rounds), or a late precommit for one of the last LateCommitWindow+1
// committed blocks. Anything else is
// dropped before any signature check and is never relayed.
func (e *Engine) inWindow(h, r uint64, latePrecommit bool) bool {
	H, R := e.curHeight.Load(), e.curRound.Load()
	switch {
	case H == 0:
		return false // not running yet
	case h == H:
		return r <= R+MaxRoundsAhead
	case h == H+1:
		return r <= MaxRoundsAhead
	case h < H:
		// A late precommit for a recently committed block: it can still be
		// credited (ParentSigners / LateSigners of later proposals).
		return latePrecommit && h+1+core.LateCommitWindow >= H
	}
	return false
}

// AddProposal is called by the network layer. Signature checks run in the
// caller's goroutine so the engine loop stays fast.
//
// Returns types.ErrConsensusIgnored for a message that is well formed but not
// useful now (outside the height/round window, unknown validator set): the
// network layer must neither relay it nor punish the sender. Deduplication
// happens only after the signature verified, so a forged copy of a proposal
// cannot shadow the genuine one.
func (e *Engine) AddProposal(p *types.Proposal) error {
	if p == nil || p.Block == nil || p.Block.Number() != p.Height {
		return errors.New("malformed proposal")
	}
	if !e.inWindow(p.Height, p.Round, false) {
		return types.ErrConsensusIgnored
	}
	if p.Block.Stripped().Size() > core.MaxBlockSize {
		return errors.New("proposed block too large")
	}
	vs, err := e.chain.ValidatorSetAt(p.Height)
	if err != nil {
		return types.ErrConsensusIgnored
	}
	if p.Proposer != vs.Proposer(p.Height, p.Round) {
		return errors.New("proposal from wrong proposer")
	}
	msg := types.ProposalSignBytes(e.chain.Config().ChainID, p)
	rec, _ := vs.Get(p.Proposer)
	if !pq.Verify(rec.PublicKey(), types.DomainProposal, msg, p.Sig) {
		return errors.New("invalid proposal signature")
	}
	if _, dup := e.seen.LoadOrStore(types.RLPHashBytes(msg), struct{}{}); dup {
		return nil
	}
	e.post(proposalEvent{p})
	return nil
}

// AddVote is called by the network layer (see AddProposal for the results).
func (e *Engine) AddVote(v *types.Vote) error {
	if v == nil || (v.Type != types.Prevote && v.Type != types.Precommit) {
		return errors.New("malformed vote")
	}
	if !e.inWindow(v.Height, v.Round, v.Type == types.Precommit) {
		return types.ErrConsensusIgnored
	}
	key := v.Hash()
	if _, dup := e.seen.Load(key); dup {
		return nil
	}
	vs, err := e.chain.ValidatorSetAt(v.Height)
	if err != nil {
		return types.ErrConsensusIgnored
	}
	if err := vs.VerifyVote(e.chain.Config().ChainID, v); err != nil {
		return err
	}
	if _, dup := e.seen.LoadOrStore(key, struct{}{}); dup {
		return nil
	}
	e.post(voteEvent{v})
	return nil
}

func (e *Engine) post(ev interface{}) {
	select {
	case e.events <- ev:
	default:
		e.log.Warn("consensus event queue full, dropping message")
	}
}

// after delivers ev on the timeout channel; timers are never dropped (a lost
// timeout could stall a round forever).
func (e *Engine) after(d time.Duration, ev interface{}) {
	time.AfterFunc(d, func() {
		select {
		case e.timeouts <- ev:
		case <-e.stopped: // engine gone: do not block this timer goroutine forever
		}
	})
}

// Run drives consensus until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	defer close(e.stopped)
	heads := e.chain.SubscribeChainHead()
	tick := time.NewTicker(e.cfg.Rebroadcast)
	defer tick.Stop()
	e.enterHeight()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heads:
			e.handle(headEvent{})
		case <-tick.C:
			m := e.mine
			if len(m) > 4 {
				m = m[len(m)-4:] // current round's proposal/prevote/precommit (+ previous)
			}
			for _, msg := range m {
				e.cfg.Broadcast(msg)
			}
		case ev := <-e.timeouts:
			e.handle(ev)
		case ev := <-e.events:
			e.handle(ev)
		}
	}
}

func (e *Engine) handle(ev interface{}) {
	switch ev := ev.(type) {
	case headEvent:
		if head := e.chain.CurrentBlock(); head.Number() >= e.height {
			// The block may have been imported from the network with a
			// certificate that lacks precommits we already hold (including
			// our own): merge them so reward participation counts everyone.
			if head.Number() == e.height {
				for _, set := range e.precommits {
					for _, v := range set.votes {
						if v.BlockHash == head.Hash() {
							e.chain.AddLateCommitSig(v)
						}
					}
				}
			}
			e.enterHeight() // committed (by us or via sync)
			return
		}
	case startEvent:
		if ev.height == e.height && !e.started {
			e.started = true
			e.startRound(0)
		}
	case proposalEvent:
		switch {
		case ev.p.Height == e.height:
			if _, ok := e.proposals[ev.p.Round]; !ok {
				e.proposals[ev.p.Round] = ev.p
			}
		case ev.p.Height == e.height+1 && len(e.future) < 1024:
			e.future = append(e.future, ev)
		}
	case voteEvent:
		switch {
		case ev.v.Height == e.height:
			e.addVote(ev.v)
		case ev.v.Height == e.height+1 && len(e.future) < 1024:
			e.future = append(e.future, ev)
		case ev.v.Height < e.height && ev.v.Type == types.Precommit:
			// A late precommit for a recently committed block: add it to that
			// block's stored certificate, so a later proposer credits it
			// (ParentSigners for the head, LateSigners for older blocks).
			if err := e.chain.AddLateCommitSig(ev.v); err == nil {
				e.log.Debug("added late precommit to head certificate", "height", ev.v.Height, "validator", ev.v.Validator)
			}
		}
	case timeoutEvent:
		e.onTimeout(ev)
	}
	e.process()
}

func (e *Engine) setStatus() {
	names := map[Step]string{StepPropose: "propose", StepPrevote: "prevote", StepPrecommit: "precommit"}
	e.curRound.Store(e.round)
	e.curHeight.Store(e.height)
	e.statusMu.Lock()
	e.status = Status{Height: e.height, Round: e.round, Step: names[e.step], Locked: e.lockedBlock != nil}
	e.statusMu.Unlock()
}

// enterHeight resets state for head+1 and schedules round 0 at the block slot.
func (e *Engine) enterHeight() {
	parent := e.chain.CurrentBlock()
	e.height = parent.Number() + 1
	e.round, e.step, e.started = 0, StepPropose, false
	e.lockedRound, e.lockedBlock, e.validRound, e.validBlock = -1, nil, -1, nil
	e.proposals = map[uint64]*types.Proposal{}
	e.validity = map[common.Hash]error{}
	e.prevotes = map[uint64]*voteSet{}
	e.precommits = map[uint64]*voteSet{}
	e.fired = map[string]bool{}
	e.mine = nil
	e.seen.Range(func(k, _ interface{}) bool { e.seen.Delete(k); return true })
	vs, err := e.chain.ValidatorSetAt(e.height)
	if err != nil {
		e.log.Error("no validator set for height", "height", e.height, "err", err)
		return
	}
	e.valset = vs
	e.setStatus()
	// After a restart: announce again the votes signed at this height before
	// the stop. The old process may have been the only sender, and the
	// signer will refuse to sign anything else at those positions.
	if e.isValidator() {
		for _, v := range e.cfg.Signer.PersistedVotes(e.height) {
			e.log.Info("re-announcing vote signed before restart", "type", v.Type, "height", v.Height, "round", v.Round, "block", v.BlockHash)
			e.addVote(v)
			e.mine = append(e.mine, v)
		}
	}

	future := e.future
	e.future = nil
	for _, ev := range future {
		e.handle(ev)
	}
	// Start the next height at the block slot, but never sooner than
	// CommitGrace after the commit: block times are whole seconds, so a block
	// committed late in a second would otherwise be followed by a proposal
	// built before the other validators' precommits arrive.
	slot := time.Unix(int64(parent.Time()+e.chain.Config().BlockPeriod), 0)
	d := time.Until(slot)
	if d < e.cfg.CommitGrace {
		d = e.cfg.CommitGrace
	}
	e.after(d, startEvent{e.height})
}

func (e *Engine) isValidator() bool {
	return e.cfg.Signer != nil && e.valset != nil && e.valset.Contains(e.cfg.Signer.Address())
}

func (e *Engine) startRound(r uint64) {
	e.round, e.step = r, StepPropose
	e.setStatus()
	if e.isValidator() && e.valset.Proposer(e.height, r) == e.cfg.Signer.Address() {
		e.propose()
	}
	e.after(e.cfg.TimeoutPropose+time.Duration(r)*e.cfg.TimeoutDelta, timeoutEvent{e.height, r, StepPropose})
}

func (e *Engine) propose() {
	p := &types.Proposal{Height: e.height, Round: e.round}
	if e.validBlock != nil {
		p.Block, p.HasPOL, p.POLRound = e.validBlock, true, uint64(e.validRound)
	} else {
		parent := e.chain.CurrentBlock()
		ts := parent.Time() + e.chain.Config().BlockPeriod
		if now := uint64(time.Now().Unix()); now > ts {
			ts = now
		}
		res, err := e.chain.BuildBlock(ts, e.cfg.Pool.Pending(), e.cfg.Signer.Key())
		if err != nil {
			e.log.Error("build block failed", "height", e.height, "err", err)
			return
		}
		for tx := range res.Dropped {
			e.cfg.Pool.Remove(tx)
		}
		p.Block = res.Block
	}
	if err := e.cfg.Signer.SignProposal(p); err != nil {
		e.log.Error("sign proposal", "err", err)
		return
	}
	e.log.Debug("proposing", "height", e.height, "round", e.round, "txs", len(p.Block.Transactions()), "pol", p.HasPOL)
	e.proposals[e.round] = p
	e.mine = append(e.mine, p)
	e.cfg.Broadcast(p)
}

func (e *Engine) votes(t types.VoteType, r uint64) *voteSet {
	m := e.prevotes
	if t == types.Precommit {
		m = e.precommits
	}
	vs := m[r]
	if vs == nil {
		vs = newVoteSet()
		m[r] = vs
	}
	return vs
}

func (e *Engine) addVote(v *types.Vote) {
	if conflict := e.votes(v.Type, v.Round).add(v); conflict != nil {
		e.log.Warn("EQUIVOCATION: validator signed conflicting votes", "validator", v.Validator,
			"height", v.Height, "round", v.Round, "type", v.Type, "a", conflict.BlockHash, "b", v.BlockHash)
	}
}

func (e *Engine) castVote(t types.VoteType, h common.Hash) {
	if !e.isValidator() {
		return
	}
	v, err := e.cfg.Signer.SignVote(t, e.height, e.round, h)
	if errors.Is(err, ErrDoubleSign) {
		// Typically after a restart: the signer already holds a signature
		// for this position (or a later one) that the engine has forgotten.
		// Re-send the persisted vote if it is for exactly this position.
		if pv := e.cfg.Signer.PersistedVote(t, e.height, e.round); pv != nil {
			e.log.Warn("re-sending vote signed before restart", "type", t, "height", e.height, "round", e.round,
				"block", pv.BlockHash, "wanted", h)
			v, err = pv, nil
		}
	}
	if err != nil {
		e.log.Error("sign vote", "type", t, "height", e.height, "round", e.round, "err", err)
		// Not voting must never stall the round. The prevote/precommit
		// timeouts are normally armed by seeing 2f+1 votes; if every
		// validator is refused (all restarted mid-round), no votes arrive,
		// so arm this step's timeout ourselves: the round then fails and
		// round r+1 is free to sign.
		switch t {
		case types.Prevote:
			if e.once(rk("tprevote", e.round)) {
				e.after(e.cfg.TimeoutVote+time.Duration(e.round)*e.cfg.TimeoutDelta/2, timeoutEvent{e.height, e.round, StepPrevote})
			}
		case types.Precommit:
			if e.once(rk("tprecommit", e.round)) {
				e.after(e.cfg.TimeoutVote+time.Duration(e.round)*e.cfg.TimeoutDelta/2, timeoutEvent{e.height, e.round, StepPrecommit})
			}
		}
		return
	}
	e.addVote(v)
	e.mine = append(e.mine, v)
	e.cfg.Broadcast(v)
}

// valid validates (and caches) a proposed block.
func (e *Engine) valid(b *types.Block) bool {
	h := b.Hash()
	if err, ok := e.validity[h]; ok {
		return err == nil
	}
	err := e.chain.ValidateProposal(b)
	if err != nil {
		e.log.Warn("invalid proposed block", "height", b.Number(), "hash", h, "err", err)
	}
	e.validity[h] = err
	return err == nil
}

func (e *Engine) blockFor(h common.Hash) *types.Block {
	for _, p := range e.proposals {
		if p.Block.Hash() == h {
			return p.Block
		}
	}
	return nil
}

func (e *Engine) once(key string) bool {
	if e.fired[key] {
		return false
	}
	e.fired[key] = true
	return true
}

func rk(name string, r uint64) string { return fmt.Sprintf("%s/%d", name, r) }

// process applies the Tendermint upon-rules until nothing changes.
func (e *Engine) process() {
	if e.valset == nil {
		return
	}
	q := e.valset.Quorum()
	for changed := true; changed; {
		changed = false

		// Commit: 2f+1 precommits for B in any round.
		for r, set := range e.precommits {
			if h, ok := set.quorumFor(q); ok && h != (common.Hash{}) {
				if b := e.blockFor(h); b != nil {
					e.commit(b, r, set)
					return
				}
			}
		}
		if !e.started {
			return
		}
		r := e.round

		// Prevote on the proposal of this round.
		if p := e.proposals[r]; p != nil && e.step == StepPropose {
			b := p.Block
			vote := common.Hash{}
			if !p.HasPOL {
				if e.valid(b) && (e.lockedRound < 0 || e.lockedBlock.Hash() == b.Hash()) {
					vote = b.Hash()
				}
				e.step = StepPrevote
				e.castVote(types.Prevote, vote)
				changed = true
			} else if p.POLRound < r {
				if h, ok := e.votes(types.Prevote, p.POLRound).quorumFor(q); ok && h == b.Hash() {
					if e.valid(b) && (e.lockedRound <= int64(p.POLRound) || e.lockedBlock.Hash() == b.Hash()) {
						vote = b.Hash()
					}
					e.step = StepPrevote
					e.castVote(types.Prevote, vote)
					changed = true
				}
			}
		}

		pv := e.votes(types.Prevote, r)
		// Polka for the proposal: lock and precommit.
		if p := e.proposals[r]; p != nil && e.step >= StepPrevote {
			if h, ok := pv.quorumFor(q); ok && h == p.Block.Hash() && e.valid(p.Block) && e.once(rk("polka", r)) {
				if e.step == StepPrevote {
					e.lockedRound, e.lockedBlock = int64(r), p.Block
					e.step = StepPrecommit
					e.castVote(types.Precommit, h)
				}
				e.validRound, e.validBlock = int64(r), p.Block
				changed = true
			}
		}
		// Polka for nil: precommit nil.
		if e.step == StepPrevote {
			if h, ok := pv.quorumFor(q); ok && h == (common.Hash{}) {
				e.step = StepPrecommit
				e.castVote(types.Precommit, common.Hash{})
				changed = true
			}
		}
		// 2f+1 prevotes of any kind: start prevote timeout.
		if e.step == StepPrevote && pv.total() >= q && e.once(rk("tprevote", r)) {
			e.after(e.cfg.TimeoutVote+time.Duration(r)*e.cfg.TimeoutDelta/2, timeoutEvent{e.height, r, StepPrevote})
		}
		// 2f+1 precommits of any kind: start precommit timeout.
		if e.votes(types.Precommit, r).total() >= q && e.once(rk("tprecommit", r)) {
			e.after(e.cfg.TimeoutVote+time.Duration(r)*e.cfg.TimeoutDelta/2, timeoutEvent{e.height, r, StepPrecommit})
		}
		// Round skip: f+1 validators already in a later round.
		for rr := range e.prevotes {
			if rr > r && e.signersIn(rr) > e.valset.MaxFaulty() {
				e.startRound(rr)
				changed = true
				break
			}
		}
		if !changed {
			for rr := range e.precommits {
				if rr > r && e.signersIn(rr) > e.valset.MaxFaulty() {
					e.startRound(rr)
					changed = true
					break
				}
			}
		}
		e.setStatus()
	}
}

func (e *Engine) signersIn(r uint64) int {
	seen := map[common.Address]bool{}
	for a := range e.votes(types.Prevote, r).votes {
		seen[a] = true
	}
	for a := range e.votes(types.Precommit, r).votes {
		seen[a] = true
	}
	return len(seen)
}

func (e *Engine) onTimeout(t timeoutEvent) {
	if t.height != e.height || !e.started {
		return
	}
	switch t.step {
	case StepPropose:
		if t.round == e.round && e.step == StepPropose {
			e.log.Debug("propose timeout", "height", e.height, "round", e.round)
			e.step = StepPrevote
			e.castVote(types.Prevote, common.Hash{})
		}
	case StepPrevote:
		if t.round == e.round && e.step == StepPrevote {
			e.step = StepPrecommit
			e.castVote(types.Precommit, common.Hash{})
		}
	case StepPrecommit:
		if t.round == e.round {
			e.log.Info("round failed, moving to next round", "height", e.height, "round", e.round)
			e.startRound(e.round + 1)
		}
	}
}

func (e *Engine) commit(b *types.Block, r uint64, set *voteSet) {
	cert := &types.CommitCert{Height: e.height, Round: r, BlockHash: b.Hash()}
	for i, v := range e.valset.Validators {
		if vote := set.votes[v.Address]; vote != nil && vote.BlockHash == b.Hash() {
			cert.Sigs = append(cert.Sigs, types.CommitSig{Index: uint32(i), Sig: vote.Sig})
		}
	}
	err := e.chain.InsertBlock(b, cert)
	switch {
	case err == nil:
		e.log.Info("committed block", "number", b.Number(), "hash", b.Hash().TerminalString(), "round", r,
			"txs", len(b.Transactions()), "signers", len(cert.Sigs), "certSize", cert.Size())
	case errors.Is(err, core.ErrKnownBlock):
	default:
		e.log.Error("commit failed", "number", b.Number(), "err", err)
		return
	}
	e.enterHeight()
}

// voteSet holds one validator's vote per (round, type).
type voteSet struct {
	votes map[common.Address]*types.Vote
	count map[common.Hash]int
}

func newVoteSet() *voteSet {
	return &voteSet{votes: map[common.Address]*types.Vote{}, count: map[common.Hash]int{}}
}

// add records v; it returns the earlier vote if v conflicts with it.
func (s *voteSet) add(v *types.Vote) *types.Vote {
	if old, ok := s.votes[v.Validator]; ok {
		if old.BlockHash != v.BlockHash {
			return old
		}
		return nil
	}
	s.votes[v.Validator] = v
	s.count[v.BlockHash]++
	return nil
}

func (s *voteSet) total() int { return len(s.votes) }

func (s *voteSet) quorumFor(q int) (common.Hash, bool) {
	for h, n := range s.count {
		if n >= q {
			return h, true
		}
	}
	return common.Hash{}, false
}
