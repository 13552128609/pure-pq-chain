package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// parseArgs converts a JSON array into Go values for simple ABI types
// (address, bool, string, bytes, uintN/intN as decimal string or number).
func parseArgs(inputs abi.Arguments, js string) ([]interface{}, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(js), &raw); err != nil {
		return nil, fmt.Errorf("--args must be a JSON array: %w", err)
	}
	if len(raw) != len(inputs) {
		return nil, fmt.Errorf("constructor takes %d arguments, got %d", len(inputs), len(raw))
	}
	out := make([]interface{}, len(raw))
	for i, in := range inputs {
		var s string
		if err := json.Unmarshal(raw[i], &s); err != nil {
			s = string(raw[i]) // numbers / booleans unquoted
		}
		switch in.Type.T {
		case abi.AddressTy:
			out[i] = common.HexToAddress(s)
		case abi.BoolTy:
			out[i] = s == "true"
		case abi.StringTy:
			out[i] = s
		case abi.BytesTy:
			out[i] = common.FromHex(s)
		case abi.UintTy, abi.IntTy:
			v, ok := new(big.Int).SetString(s, 0)
			if !ok {
				return nil, fmt.Errorf("argument %d: bad integer %q", i, s)
			}
			if in.Type.Size <= 64 {
				return nil, fmt.Errorf("argument %d: only uint256/int256 supported", i)
			}
			out[i] = v
		default:
			return nil, fmt.Errorf("argument %d: unsupported type %s", i, in.Type)
		}
	}
	return out, nil
}
