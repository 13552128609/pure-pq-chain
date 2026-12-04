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
// changes pending for the next epoch.
func (api *PQAPI) GetValidators() map[string]interface{} {
	c := api.b.Chain
	vs := c.CurrentValidators()
	next := c.CurrentBlock().Number() + 1
	var cur []core.Validator
	for _, r := range vs.Validators {
		cur = append(cur, core.ValidatorFromRecord(r))
	}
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
		"quorum": vs.Quorum(), "validators": cur, "pendingChanges": pending,
	}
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
