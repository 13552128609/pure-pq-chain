// Package consensus implements the Tendermint-style BFT engine and the
// double-sign-protected validator signer.
package consensus

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// Step orders signatures within a (height, round).
type Step uint8

const (
	StepPropose   Step = 1
	StepPrevote   Step = 2
	StepPrecommit Step = 3
)

// ErrDoubleSign is returned when a signature would conflict with one this
// validator already produced (or would regress in height/round/step).
var ErrDoubleSign = errors.New("refusing to sign: would double-sign or regress")

// signState is the last thing this validator signed. It is persisted with
// fsync BEFORE the signature leaves the process, so a crash right after
// signing can never lead to a conflicting signature on restart.
type signState struct {
	Height    uint64
	Round     uint64
	Step      Step
	SignBytes []byte
	Sig       []byte
	// Votes are the last maxKeptVotes votes signed at Height (oldest first),
	// so a restarted validator can re-send them: the engine forgets its own
	// votes on restart, and a prevote that only the old process sent may be
	// what the other validators need for a quorum. Absent in older files.
	Votes []signedMsg `json:",omitempty"`
}

type signedMsg struct {
	SignBytes []byte
	Sig       []byte
}

// maxKeptVotes covers the prevote and precommit of the last two rounds, the
// same window the engine rebroadcasts.
const maxKeptVotes = 4

func (s *signState) cmp(h, r uint64, st Step) int {
	switch {
	case h != s.Height:
		return cmpU(h, s.Height)
	case r != s.Round:
		return cmpU(r, s.Round)
	default:
		return cmpU(uint64(st), uint64(s.Step))
	}
}

func cmpU(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// Signer wraps the validator key with double-sign protection.
type Signer struct {
	key     *pq.PrivateKey
	chainID *big.Int
	path    string // "" = in-memory only (tests)

	mu    sync.Mutex
	state signState
}

// NewSigner loads (or initialises) the sign state stored at path.
func NewSigner(key *pq.PrivateKey, chainID *big.Int, path string) (*Signer, error) {
	s := &Signer{key: key, chainID: chainID, path: path}
	if path == "" {
		return s, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("corrupt sign state %s: %w (refusing to start)", path, err)
	}
	return s, nil
}

func (s *Signer) Address() common.Address { return s.key.Address() }
func (s *Signer) Key() *pq.PrivateKey     { return s.key }

// LastSigned reports the persisted high-water mark.
func (s *Signer) LastSigned() (uint64, uint64, Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Height, s.state.Round, s.state.Step
}

// sign is the single guarded entry point for every consensus signature.
func (s *Signer) sign(h, r uint64, st Step, domain string, msg []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch c := s.state.cmp(h, r, st); {
	case c < 0:
		return nil, fmt.Errorf("%w: at %d/%d/%d, asked %d/%d/%d", ErrDoubleSign, s.state.Height, s.state.Round, s.state.Step, h, r, st)
	case c == 0:
		if bytes.Equal(s.state.SignBytes, msg) {
			return append([]byte(nil), s.state.Sig...), nil // idempotent re-send
		}
		return nil, fmt.Errorf("%w: conflicting message at %d/%d/%d", ErrDoubleSign, h, r, st)
	}
	sig, err := s.key.Sign(domain, msg)
	if err != nil {
		return nil, err
	}
	next := signState{Height: h, Round: r, Step: st, SignBytes: msg, Sig: sig}
	if s.state.Height == h {
		next.Votes = append(next.Votes, s.state.Votes...)
	}
	if st != StepPropose {
		next.Votes = append(next.Votes, signedMsg{SignBytes: msg, Sig: sig})
		if n := len(next.Votes); n > maxKeptVotes {
			next.Votes = next.Votes[n-maxKeptVotes:]
		}
	}
	if err := s.persist(&next); err != nil {
		return nil, fmt.Errorf("persist sign state: %w", err)
	}
	s.state = next
	return sig, nil
}

func (s *Signer) persist(st *signState) error {
	if s.path == "" {
		return nil
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// SignVote signs a prevote/precommit.
func (s *Signer) SignVote(t types.VoteType, height, round uint64, blockHash common.Hash) (*types.Vote, error) {
	st := StepPrevote
	if t == types.Precommit {
		st = StepPrecommit
	}
	sig, err := s.sign(height, round, st, types.DomainVote, types.VoteSignBytes(s.chainID, t, height, round, blockHash))
	if err != nil {
		return nil, err
	}
	return &types.Vote{Type: t, Height: height, Round: round, BlockHash: blockHash, Validator: s.Address(), Sig: sig}, nil
}

// PersistedVotes returns the votes this validator signed at height and
// still holds in its persisted sign state (oldest first).
//
// After a restart the engine has forgotten the votes it cast, and its new
// choice for the same position (typically nil after a propose timeout) can
// differ from what it signed before the stop. The signer correctly refuses
// that second vote; re-sending the original instead is not a double-sign,
// and the other validators may need it for a quorum.
func (s *Signer) PersistedVotes(height uint64) []*types.Vote {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Height != height {
		return nil
	}
	msgs := s.state.Votes
	if len(msgs) == 0 && s.state.Step != StepPropose { // sign state written before Votes existed
		msgs = []signedMsg{{s.state.SignBytes, s.state.Sig}}
	}
	var out []*types.Vote
	for _, m := range msgs {
		cid, t, h, r, hash, err := types.ParseVoteSignBytes(m.SignBytes)
		if err != nil || cid == nil || cid.Cmp(s.chainID) != 0 || h != height || len(m.Sig) == 0 ||
			(t != types.Prevote && t != types.Precommit) {
			continue
		}
		out = append(out, &types.Vote{Type: t, Height: h, Round: r, BlockHash: hash, Validator: s.Address(),
			Sig: append([]byte(nil), m.Sig...)})
	}
	return out
}

// PersistedVote returns the persisted vote at exactly (height, round, t), or nil.
func (s *Signer) PersistedVote(t types.VoteType, height, round uint64) *types.Vote {
	for _, v := range s.PersistedVotes(height) {
		if v.Type == t && v.Round == round {
			return v
		}
	}
	return nil
}

// SignProposal signs a proposal for (height, round).
func (s *Signer) SignProposal(p *types.Proposal) error {
	sig, err := s.sign(p.Height, p.Round, StepPropose, types.DomainProposal, types.ProposalSignBytes(s.chainID, p))
	if err != nil {
		return err
	}
	p.Proposer, p.Sig = s.Address(), sig
	return nil
}
