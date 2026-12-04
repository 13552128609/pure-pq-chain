package rpcapi

import (
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// PQAPI exposes chain-specific information.
type PQAPI struct{ b *Backend }

func pqAlgName(a uint8) string { return pq.Alg(a).String() }

// GetValidators returns the active validator set.
func (api *PQAPI) GetValidators() []core.Validator {
	return api.b.Chain.Genesis().Validators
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
