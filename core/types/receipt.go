package types

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	ReceiptStatusFailed     = uint64(0)
	ReceiptStatusSuccessful = uint64(1)
)

// Receipt records the outcome of a transaction. Only the consensus fields
// (Status, CumulativeGasUsed, GasUsed, TxHash) are hashed into ReceiptRoot.
// Logs will be added with the EVM.
type Receipt struct {
	Status            uint64
	CumulativeGasUsed uint64
	GasUsed           uint64
	TxHash            common.Hash
	Logs              []*gethtypes.Log

	// Derived lookup fields (not part of consensus encoding).
	BlockHash   common.Hash     `rlp:"-"`
	BlockNumber uint64          `rlp:"-"`
	TxIndex     uint            `rlp:"-"`
	From        common.Address  `rlp:"-"`
	To          *common.Address `rlp:"-"`
	GasPrice    uint64          `rlp:"-"`

	ContractAddress common.Address `rlp:"-"`
}

type Receipts []*Receipt

func (r Receipts) Len() int { return len(r) }
func (r Receipts) EncodeIndex(i int, w *bytes.Buffer) {
	rlp.Encode(w, r[i])
}
