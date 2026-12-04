// Command doublesign simulates a misbehaving validator for tests: it signs
// two conflicting precommits for the same height and round with a validator
// keystore (bypassing the node's double-sign protection) and writes them as
// evidence JSON for `pqwallet evidence-submit`.
//
//	doublesign --key validator.json --password-file pw --chainid 7777 --height 5 --out ev.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func main() {
	keyFile := flag.String("key", "", "validator keystore")
	pwFile := flag.String("password-file", "", "password file")
	chainID := flag.Int64("chainid", 7777, "chain id")
	height := flag.Uint64("height", 1, "height to equivocate at")
	out := flag.String("out", "evidence.json", "output file")
	flag.Parse()
	pw, _ := os.ReadFile(*pwFile)
	k, err := pq.LoadKeyFile(*keyFile, strings.TrimSpace(string(pw)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	vote := func(h common.Hash) types.Vote {
		sig, _ := k.Sign(types.DomainVote, types.VoteSignBytes(big.NewInt(*chainID), types.Precommit, *height, 0, h))
		return types.Vote{Type: types.Precommit, Height: *height, BlockHash: h, Validator: k.Address(), Sig: sig}
	}
	ev := types.DoubleSignEvidence{A: vote(common.HexToHash("0xaa")), B: vote(common.HexToHash("0xbb"))}
	data, _ := json.MarshalIndent(&ev, "", "  ")
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("wrote conflicting precommits of %s at height %d to %s\n", k.Address(), *height, *out)
}
