package p2p

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Consensus is the engine the server feeds proposals and votes into.
type Consensus interface {
	AddProposal(*types.Proposal) error
	AddVote(*types.Vote) error
}

// SetConsensus attaches the BFT engine (validators only).
func (s *Server) SetConsensus(c Consensus) {
	s.consMu.Lock()
	s.consensus = c
	s.consMu.Unlock()
}

func consHash(code byte, payload []byte) common.Hash {
	return types.RLPHashBytes(append([]byte{code}, payload...))
}

// onConsensus validates a proposal/vote (signature checks happen in the
// engine's Add* methods), then relays it to the other validator peers so a
// missing direct link does not stall the round.
//
// A message is recorded in seenCons only once the engine accepted it. One
// the engine could not use yet (no engine attached, height or round outside
// its window, unknown validator set) is not recorded: validators rebroadcast
// the same bytes every few seconds, and a recorded hash would make us drop
// every later copy - by the time the message became usable, we could no
// longer receive it.
func (s *Server) onConsensus(p *Peer, code byte, payload []byte) error {
	h := consHash(code, payload)
	p.knownCon.Add(h)
	if s.seenCons.Has(h) {
		return nil
	}

	s.consMu.RLock()
	c := s.consensus
	s.consMu.RUnlock()
	if c == nil {
		// No engine (sentry / full node): we cannot verify the message, so we
		// must not relay it. Validators are connected to each other directly.
		return nil
	}

	var err error
	var msg interface{}
	switch code {
	case msgProposal:
		prop := new(types.Proposal)
		if rlp.DecodeBytes(payload, prop) != nil {
			return errProtocol
		}
		msg = prop
		err = c.AddProposal(prop)
	case msgVote:
		v := new(types.Vote)
		if rlp.DecodeBytes(payload, v) != nil {
			return errProtocol
		}
		msg = v
		err = c.AddVote(v)
	}
	if errors.Is(err, types.ErrConsensusIgnored) {
		return nil // not verified: neither record, relay nor penalize
	}
	if err != nil {
		s.log.Warn("invalid consensus message", "peer", p.String(), "err", err)
		return errProtocol
	}
	s.seenCons.Add(h)
	s.relayConsensus(code, h, msg, p)
	return nil
}

// BroadcastConsensus sends an engine-produced proposal or vote to all
// validator peers (re-sends of the same message are deduplicated per peer
// only after delivery, so periodic rebroadcast reaches late joiners).
func (s *Server) BroadcastConsensus(msg interface{}) {
	var code byte
	switch msg.(type) {
	case *types.Proposal:
		code = msgProposal
	case *types.Vote:
		code = msgVote
	default:
		return
	}
	payload, err := rlp.EncodeToBytes(msg)
	if err != nil {
		return
	}
	h := consHash(code, payload)
	s.seenCons.Add(h)
	s.relayConsensus(code, h, msg, nil)
}

func (s *Server) relayConsensus(code byte, h common.Hash, msg interface{}, from *Peer) {
	vs := s.chain.CurrentValidators()
	for _, q := range s.Peers() {
		if q == from || !q.trusted || q.knownCon.Has(h) {
			continue
		}
		if vs == nil || !vs.HasNode(q.id) {
			continue // sentries do not need consensus traffic
		}
		q.knownCon.Add(h)
		q.send(code, msg)
	}
}
