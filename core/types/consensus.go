package types

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// ErrConsensusIgnored is returned by the engine for a well-formed consensus
// message that is not useful now (outside the height/round window, or its
// validator set is not known yet). The network layer must not relay it (it was
// not verified) and must not penalize the sender for it.
var ErrConsensusIgnored = errors.New("consensus message ignored")

// Domain separation for consensus signatures.
const (
	DomainVote     = "PQCHAIN/VOTE/v1"
	DomainProposal = "PQCHAIN/PROPOSAL/v1"
	DomainValset   = "PQCHAIN/VALSET/v1"
)

// VoteType distinguishes the two BFT voting steps.
type VoteType uint8

const (
	Prevote   VoteType = 1
	Precommit VoteType = 2
)

func (t VoteType) String() string {
	switch t {
	case Prevote:
		return "prevote"
	case Precommit:
		return "precommit"
	}
	return "unknown"
}

// Vote is a signed prevote or precommit. A zero BlockHash is a nil vote.
type Vote struct {
	Type      VoteType
	Height    uint64
	Round     uint64
	BlockHash common.Hash
	Validator common.Address
	Sig       []byte
}

type voteSignBytes struct {
	ChainID   *big.Int
	Type      VoteType
	Height    uint64
	Round     uint64
	BlockHash common.Hash
}

// VoteSignBytes is the message a validator signs for a vote.
func VoteSignBytes(chainID *big.Int, t VoteType, height, round uint64, h common.Hash) []byte {
	b, _ := rlp.EncodeToBytes(&voteSignBytes{chainID, t, height, round, h})
	return b
}

// ParseVoteSignBytes decodes a message produced by VoteSignBytes. It lets a
// restarted validator rebuild the vote it persisted before stopping.
func ParseVoteSignBytes(b []byte) (chainID *big.Int, t VoteType, height, round uint64, h common.Hash, err error) {
	var d voteSignBytes
	if err = rlp.DecodeBytes(b, &d); err != nil {
		return nil, 0, 0, 0, common.Hash{}, err
	}
	return d.ChainID, d.Type, d.Height, d.Round, d.BlockHash, nil
}

// Hash identifies a vote (for gossip dedupe).
func (v *Vote) Hash() common.Hash { return rlpHash(v) }

// Proposal announces a block for (Height, Round). POLRound is the round of
// the polka that justifies re-proposing a locked/valid block, or -1 (encoded
// as 0 with HasPOL=false).
type Proposal struct {
	Height   uint64
	Round    uint64
	HasPOL   bool
	POLRound uint64
	Block    *Block
	Proposer common.Address
	Sig      []byte
}

type proposalSignBytes struct {
	ChainID   *big.Int
	Height    uint64
	Round     uint64
	HasPOL    bool
	POLRound  uint64
	BlockHash common.Hash
}

// ProposalSignBytes is the message a proposer signs.
func ProposalSignBytes(chainID *big.Int, p *Proposal) []byte {
	b, _ := rlp.EncodeToBytes(&proposalSignBytes{chainID, p.Height, p.Round, p.HasPOL, p.POLRound, p.Block.Hash()})
	return b
}

// SignedProposal is a proposal without its block: everything the proposer's
// signature covers (the block only through its hash). Double-proposal
// evidence carries two of these, so it stays small.
type SignedProposal struct {
	Height    uint64
	Round     uint64
	HasPOL    bool
	POLRound  uint64
	BlockHash common.Hash
	Proposer  common.Address
	Sig       []byte
}

// Signed returns the signed part of p.
func (p *Proposal) Signed() SignedProposal {
	return SignedProposal{Height: p.Height, Round: p.Round, HasPOL: p.HasPOL, POLRound: p.POLRound,
		BlockHash: p.Block.Hash(), Proposer: p.Proposer, Sig: p.Sig}
}

// SignBytes is the message the proposer signed (same as ProposalSignBytes).
func (p *SignedProposal) SignBytes(chainID *big.Int) []byte {
	b, _ := rlp.EncodeToBytes(&proposalSignBytes{chainID, p.Height, p.Round, p.HasPOL, p.POLRound, p.BlockHash})
	return b
}

// CommitSig is one precommit signature inside a commit certificate,
// identified by the signer's index in the validator set (saves 20 bytes each).
type CommitSig struct {
	Index uint32
	Sig   []byte
}

// CommitCert proves that >2/3 of the validator set precommitted BlockHash at
// (Height, Round). It is stored next to the block, outside the block hash.
type CommitCert struct {
	Height    uint64
	Round     uint64
	BlockHash common.Hash
	Sigs      []CommitSig
}

// Size returns the encoded size.
func (c *CommitCert) Size() int {
	b, _ := rlp.EncodeToBytes(c)
	return len(b)
}

// BlockAndCert is the unit exchanged when syncing committed blocks. Cert may
// be nil for blocks whose certificate was pruned (they are proven by a later
// certificate through the parent-hash chain).
type BlockAndCert struct {
	Block *Block
	Cert  *CommitCert `rlp:"nil"`
}

// ValidatorRecord is a validator as stored on chain.
type ValidatorRecord struct {
	Address common.Address
	Alg     uint8
	PubKey  []byte         // consensus key (SLH-DSA)
	NodeID  common.Address // P2P identity allowed on trusted links
}

// PublicKey returns the consensus public key.
func (v ValidatorRecord) PublicKey() pq.PublicKey {
	return pq.PublicKey{Alg: pq.Alg(v.Alg), Bytes: v.PubKey}
}

// Validate checks the record is internally consistent.
func (v ValidatorRecord) Validate() error {
	pub := v.PublicKey()
	if err := pub.Validate(); err != nil {
		return err
	}
	if pub.Address() != v.Address {
		return errors.New("validator address does not match public key")
	}
	if v.NodeID == (common.Address{}) {
		return errors.New("validator node id missing")
	}
	return nil
}

// Validator set change operations.
const (
	ValsetAdd    uint8 = 1
	ValsetRemove uint8 = 2
)

// ValidatorChange is the payload of a validator-set system transaction. It
// takes effect at the start of the epoch after the one it is included in,
// and must carry approvals from a quorum of the current validator set.
type ValidatorChange struct {
	Op        uint8
	Validator ValidatorRecord
	Epoch     uint64 // epoch in which it must be included (replay protection)
	Approvals []ValsetApproval
}

// ValsetApproval is one current validator's signature over the change.
type ValsetApproval struct {
	Signer common.Address
	Sig    []byte
}

type valsetSignBytes struct {
	ChainID   *big.Int
	Op        uint8
	Validator ValidatorRecord
	Epoch     uint64
}

// SignBytes is the message validators sign to approve the change.
func (c *ValidatorChange) SignBytes(chainID *big.Int) []byte {
	b, _ := rlp.EncodeToBytes(&valsetSignBytes{chainID, c.Op, c.Validator, c.Epoch})
	return b
}

// ValidatorSysAddress is the "to" address of validator-set system transactions.
var ValidatorSysAddress = common.HexToAddress("0x000000000000000000000000000000000000fa01")

// System accounts used by the M6 incentive scheme. Their balances and
// storage are ordinary state, so every node computes the same result and the
// state root commits to it.
var (
	FeePoolAddress  = common.HexToAddress("0x000000000000000000000000000000000000fa02") // block.coinbase: collects all fees
	BondAddress     = common.HexToAddress("0x000000000000000000000000000000000000fa03") // holds validator bonds
	RewardsAddress  = common.HexToAddress("0x000000000000000000000000000000000000fa04") // participation counters, reward records
	EvidenceAddress = common.HexToAddress("0x000000000000000000000000000000000000fa05") // "to" of double-sign evidence txs
)

// DoubleSignEvidence proves that one validator signed two different votes
// for the same (type, height, round).
type DoubleSignEvidence struct {
	A, B Vote
}

// DoubleProposalEvidence proves that one validator signed two different
// proposals for the same (height, round). It is sent to EvidenceAddress like
// DoubleSignEvidence; the two encodings differ in shape (a Vote has 6 fields,
// a SignedProposal 7), so a payload decodes as exactly one of them.
type DoubleProposalEvidence struct {
	A, B SignedProposal
}

// DecodeEvidence decodes an evidence transaction payload into a
// *DoubleSignEvidence or a *DoubleProposalEvidence.
func DecodeEvidence(data []byte) (interface{}, error) {
	v := new(DoubleSignEvidence)
	errV := rlp.DecodeBytes(data, v)
	if errV == nil {
		return v, nil
	}
	p := new(DoubleProposalEvidence)
	if err := rlp.DecodeBytes(data, p); err == nil {
		return p, nil
	}
	return nil, errV
}
