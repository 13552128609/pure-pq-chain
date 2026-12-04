package core

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// MaxValidators bounds the set (commit certificates grow linearly with it).
const MaxValidators = 64

// ValidatorSet is the ordered validator set of one epoch.
type ValidatorSet struct {
	Validators []types.ValidatorRecord
	index      map[common.Address]int
	nodes      map[common.Address]bool
}

// NewValidatorSet validates records and builds lookup tables.
func NewValidatorSet(vs []types.ValidatorRecord) (*ValidatorSet, error) {
	if len(vs) == 0 || len(vs) > MaxValidators {
		return nil, fmt.Errorf("validator set size %d out of range", len(vs))
	}
	s := &ValidatorSet{Validators: vs, index: map[common.Address]int{}, nodes: map[common.Address]bool{}}
	for i, v := range vs {
		if err := v.Validate(); err != nil {
			return nil, fmt.Errorf("validator %d: %w", i, err)
		}
		if _, dup := s.index[v.Address]; dup {
			return nil, fmt.Errorf("duplicate validator %s", v.Address)
		}
		if s.nodes[v.NodeID] {
			return nil, fmt.Errorf("duplicate node id %s", v.NodeID)
		}
		s.index[v.Address] = i
		s.nodes[v.NodeID] = true
	}
	return s, nil
}

func (s *ValidatorSet) Size() int { return len(s.Validators) }

// Quorum is the BFT threshold: floor(2n/3)+1 (5 of 7, 3 of 4, 1 of 1).
func (s *ValidatorSet) Quorum() int { return 2*len(s.Validators)/3 + 1 }

// MaxFaulty is f = n - quorum.
func (s *ValidatorSet) MaxFaulty() int { return len(s.Validators) - s.Quorum() }

// Index returns the position of addr, or -1.
func (s *ValidatorSet) Index(addr common.Address) int {
	if i, ok := s.index[addr]; ok {
		return i
	}
	return -1
}

func (s *ValidatorSet) Contains(addr common.Address) bool { return s.Index(addr) >= 0 }

// HasNode reports whether id is the P2P identity of a validator.
func (s *ValidatorSet) HasNode(id common.Address) bool { return s.nodes[id] }

// Get returns the record for addr.
func (s *ValidatorSet) Get(addr common.Address) (types.ValidatorRecord, bool) {
	i := s.Index(addr)
	if i < 0 {
		return types.ValidatorRecord{}, false
	}
	return s.Validators[i], true
}

// Proposer returns the proposer for (height, round): round robin.
func (s *ValidatorSet) Proposer(height, round uint64) common.Address {
	return s.Validators[(height+round)%uint64(len(s.Validators))].Address
}

// Hash commits to the ordered set.
func (s *ValidatorSet) Hash() common.Hash {
	b, _ := rlp.EncodeToBytes(s.Validators)
	return crypto.Keccak256Hash(b)
}

// Copy returns a deep-enough copy for applying changes.
func (s *ValidatorSet) records() []types.ValidatorRecord {
	return append([]types.ValidatorRecord(nil), s.Validators...)
}

// VerifyVote checks a vote's signer membership and signature.
func (s *ValidatorSet) VerifyVote(chainID *big.Int, v *types.Vote) error {
	rec, ok := s.Get(v.Validator)
	if !ok {
		return fmt.Errorf("vote from non-validator %s", v.Validator)
	}
	if !pq.Verify(rec.PublicKey(), types.DomainVote, types.VoteSignBytes(chainID, v.Type, v.Height, v.Round, v.BlockHash), v.Sig) {
		return errors.New("invalid vote signature")
	}
	return nil
}

// VerifyCommit checks that cert carries quorum distinct valid precommits
// for blockHash at height.
func (s *ValidatorSet) VerifyCommit(chainID *big.Int, height uint64, blockHash common.Hash, cert *types.CommitCert) error {
	if cert == nil {
		return errors.New("missing commit certificate")
	}
	if cert.Height != height || cert.BlockHash != blockHash || blockHash == (common.Hash{}) {
		return errors.New("commit certificate does not match block")
	}
	if len(cert.Sigs) < s.Quorum() || len(cert.Sigs) > s.Size() {
		return fmt.Errorf("commit certificate has %d signatures, quorum is %d", len(cert.Sigs), s.Quorum())
	}
	msg := types.VoteSignBytes(chainID, types.Precommit, height, cert.Round, blockHash)
	seen := make(map[uint32]bool, len(cert.Sigs))
	for _, cs := range cert.Sigs {
		if int(cs.Index) >= s.Size() || seen[cs.Index] {
			return errors.New("commit certificate has bad or duplicate signer index")
		}
		seen[cs.Index] = true
		if !pq.Verify(s.Validators[cs.Index].PublicKey(), types.DomainVote, msg, cs.Sig) {
			return fmt.Errorf("invalid precommit signature from validator %d", cs.Index)
		}
	}
	return nil
}

// VerifyChange checks a validator change against this (current) set,
// taking already-pending changes of the epoch into account.
func (s *ValidatorSet) VerifyChange(chainID *big.Int, epoch uint64, ch *types.ValidatorChange, pending []types.ValidatorChange) error {
	if ch.Epoch != epoch {
		return fmt.Errorf("validator change is for epoch %d, current epoch is %d", ch.Epoch, epoch)
	}
	next, err := s.Apply(pending)
	if err != nil {
		return err
	}
	switch ch.Op {
	case types.ValsetAdd:
		if err := ch.Validator.Validate(); err != nil {
			return err
		}
		if next.Contains(ch.Validator.Address) || next.HasNode(ch.Validator.NodeID) {
			return errors.New("validator or node id already in set")
		}
		if next.Size() >= MaxValidators {
			return errors.New("validator set full")
		}
	case types.ValsetRemove:
		if !next.Contains(ch.Validator.Address) {
			return errors.New("validator not in set")
		}
		if next.Size() <= 1 {
			return errors.New("cannot remove the last validator")
		}
	default:
		return errors.New("unknown validator change op")
	}
	// Approvals: quorum of the CURRENT set, distinct signers.
	msg := ch.SignBytes(chainID)
	seen := map[common.Address]bool{}
	for _, a := range ch.Approvals {
		rec, ok := s.Get(a.Signer)
		if !ok || seen[a.Signer] {
			return errors.New("approval from non-validator or duplicate signer")
		}
		if !pq.Verify(rec.PublicKey(), types.DomainValset, msg, a.Sig) {
			return fmt.Errorf("invalid approval signature from %s", a.Signer)
		}
		seen[a.Signer] = true
	}
	if len(seen) < s.Quorum() {
		return fmt.Errorf("validator change has %d approvals, quorum is %d", len(seen), s.Quorum())
	}
	return nil
}

// Apply returns the set that results from applying changes in order.
func (s *ValidatorSet) Apply(changes []types.ValidatorChange) (*ValidatorSet, error) {
	recs := s.records()
	for _, ch := range changes {
		switch ch.Op {
		case types.ValsetAdd:
			recs = append(recs, ch.Validator)
		case types.ValsetRemove:
			out := recs[:0:0]
			for _, r := range recs {
				if r.Address != ch.Validator.Address {
					out = append(out, r)
				}
			}
			recs = out
		}
	}
	return NewValidatorSet(recs)
}
