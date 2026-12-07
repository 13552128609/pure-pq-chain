package rpcapi

import (
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// PQAPI exposes chain-specific information.
type PQAPI struct{ b *Backend }

func pqAlgName(a uint8) string { return pq.Alg(a).String() }

// GetValidators returns the validator set signing the next block, plus
// changes pending for the next epoch. With an epoch argument it returns that
// epoch's set instead (no pending changes), so explorers can map historical
// commit-certificate signer indexes to validators.
func (api *PQAPI) GetValidators(epoch *hexutil.Uint64) (map[string]interface{}, error) {
	c := api.b.Chain
	if epoch != nil {
		vs, err := c.ValidatorSetForEpoch(uint64(*epoch))
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{
			"epoch": uint64(*epoch), "epochLength": c.Config().EpochLength,
			"quorum": vs.Quorum(), "validators": validatorList(vs), "pendingChanges": []interface{}{},
		}, nil
	}
	vs := c.CurrentValidators()
	next := c.CurrentBlock().Number() + 1
	var pending []map[string]interface{}
	for _, ch := range c.PendingValidatorChanges() {
		op := "add"
		if ch.Op == 2 {
			op = "remove"
		}
		pending = append(pending, map[string]interface{}{"op": op, "validator": core.ValidatorFromRecord(ch.Validator), "approvals": len(ch.Approvals)})
	}
	return map[string]interface{}{
		"epoch": c.Config().EpochOf(next), "epochLength": c.Config().EpochLength,
		"quorum": vs.Quorum(), "validators": validatorList(vs), "pendingChanges": pending,
	}, nil
}

func validatorList(vs *core.ValidatorSet) []core.Validator {
	cur := make([]core.Validator, 0, len(vs.Validators))
	for _, r := range vs.Validators {
		cur = append(cur, core.ValidatorFromRecord(r))
	}
	return cur
}

// ConsensusStatus reports this node's BFT position (validators only).
func (api *PQAPI) ConsensusStatus() interface{} {
	if api.b.Engine == nil {
		return nil
	}
	return api.b.Engine.Status()
}

// GetCommitCert returns the stored commit certificate summary of a block.
func (api *PQAPI) GetCommitCert(n hexutil.Uint64) map[string]interface{} {
	cert := api.b.Chain.GetCommitCert(uint64(n))
	if cert == nil {
		return nil
	}
	idx := make([]uint32, 0, len(cert.Sigs))
	for _, s := range cert.Sigs {
		idx = append(idx, s.Index)
	}
	return map[string]interface{}{"height": cert.Height, "round": cert.Round, "blockHash": cert.BlockHash,
		"signerIndexes": idx, "size": cert.Size()}
}

// ChainInfo summarises parameters a wallet needs.
func (api *PQAPI) ChainInfo() map[string]interface{} {
	cfg := api.b.Chain.Config()
	return map[string]interface{}{
		"chainId":        (*hexutil.Big)(cfg.ChainID),
		"network":        networkName(cfg.ChainID.Uint64()),
		"blockPeriod":    cfg.BlockPeriod,
		"minGasPrice":    (*hexutil.Big)(cfg.MinGasPrice),
		"transferGas":    core.IntrinsicGas(nil),
		"defaultSigAlg":  pq.Default.String(),
		"supportedAlgs":  []string{pq.AlgSLHDSASHAKE128s.String(), pq.AlgSLHDSASHAKE128f.String()},
		"pendingTxCount": api.b.Pool.Count(),
	}
}

// GetValidatorStatus reports the incentive state: bonds, jail, participation
// in the current epoch, last epoch rewards, fee pool and total burned.
func (api *PQAPI) GetValidatorStatus() (map[string]interface{}, error) {
	c := api.b.Chain
	vals, pool, burned, err := c.ValidatorStatuses()
	if err != nil {
		return nil, err
	}
	r := c.Config().Rewards
	next := c.CurrentBlock().Number() + 1
	return map[string]interface{}{
		"epoch": c.Config().EpochOf(next), "epochLength": c.Config().EpochLength,
		"feePool": (*hexutil.Big)(pool), "burnedTotal": (*hexutil.Big)(burned),
		"params": map[string]interface{}{
			"proposerShareBps": r.ProposerShareBps, "proposerBonusBps": r.ProposerBonusBps,
			"epochReward": (*hexutil.Big)(r.EpochReward), "validatorBond": (*hexutil.Big)(r.ValidatorBond),
			"slashBps": r.SlashBps, "minParticipationBps": r.MinParticipationBps, "inactiveBps": r.InactiveBps,
			"jailEpochs": r.JailEpochs, "evidenceMaxAgeEpochs": r.EvidenceMaxAgeEpochs,
		},
		"validators": vals,
	}, nil
}

// networkName is the named network of a chain ID, or "custom".
func networkName(id uint64) string {
	if n := core.NetworkName(id); n != "" {
		return n
	}
	return "custom"
}
