package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/wanchain/pure-pq-chain/client"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func cmdValidatorStatus(args []string) error {
	fs := flag.NewFlagSet("validator-status", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	asJSON := fs.Bool("json", false, "print raw JSON")
	fs.Parse(args)
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	var st struct {
		Epoch       uint64      `json:"epoch"`
		EpochLength uint64      `json:"epochLength"`
		FeePool     hexutil.Big `json:"feePool"`
		Burned      hexutil.Big `json:"burnedTotal"`
		Validators  []struct {
			Address       string   `json:"address"`
			Bond          *big.Int `json:"bond"`
			JailedThrough *uint64  `json:"jailedThroughEpoch"`
			Participation uint64   `json:"participationThisEpoch"`
			Blocks        uint64   `json:"blocksCountedThisEpoch"`
			LastReward    *big.Int `json:"lastEpochReward"`
			Inactive      *uint64  `json:"flaggedInactiveInEpoch"`
		} `json:"validators"`
	}
	var raw json.RawMessage
	if err := c.Call(ctx, &raw, "pq_getValidatorStatus"); err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(raw))
		return nil
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	fmt.Printf("epoch %d (length %d)  fee pool %s PQC  burned total %s PQC\n", st.Epoch, st.EpochLength,
		client.FormatCoin((*big.Int)(&st.FeePool)), client.FormatCoin((*big.Int)(&st.Burned)))
	fmt.Printf("%-44s %-14s %-14s %-18s %s\n", "validator", "bond (PQC)", "participation", "last reward (PQC)", "status")
	for _, v := range st.Validators {
		status := []string{}
		if v.JailedThrough != nil {
			status = append(status, fmt.Sprintf("JAILED through epoch %d", *v.JailedThrough))
		}
		if v.Inactive != nil {
			status = append(status, fmt.Sprintf("inactive in epoch %d", *v.Inactive))
		}
		if len(status) == 0 {
			status = append(status, "ok")
		}
		fmt.Printf("%-44s %-14s %-14s %-18s %s\n", v.Address, client.FormatCoin(v.Bond),
			fmt.Sprintf("%d/%d", v.Participation, v.Blocks), client.FormatCoin(v.LastReward), strings.Join(status, ", "))
	}
	return nil
}

// cmdEvidenceSubmit submits equivocation evidence as a system transaction:
// two conflicting votes ({"a": vote, "b": vote}, as produced by a monitor or
// tests/tools/doublesign) or two conflicting proposals ({"a": signed
// proposal, "b": signed proposal}, recognised by their "proposer" field).
// The sender receives evidenceRewardBps of the slashed amount.
func cmdEvidenceSubmit(args []string) error {
	fs := flag.NewFlagSet("evidence-submit", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	file := fs.String("file", "evidence.json", "evidence file")
	keyFile := fs.String("key", "", "funded account paying the fee")
	pwFile := fs.String("password-file", "", "password file")
	fs.Parse(args)
	data, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var probe struct{ A map[string]json.RawMessage }
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	isProposal := false
	for k := range probe.A {
		if strings.EqualFold(k, "proposer") {
			isProposal = true
		}
	}
	var payload []byte
	var offender common.Address
	var height, round uint64
	if isProposal {
		var ev types.DoubleProposalEvidence
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		payload, _ = rlp.EncodeToBytes(&ev)
		offender, height, round = ev.A.Proposer, ev.A.Height, ev.A.Round
	} else {
		var ev types.DoubleSignEvidence
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		payload, _ = rlp.EncodeToBytes(&ev)
		offender, height, round = ev.A.Validator, ev.A.Height, ev.A.Round
	}
	pw, err := password(*pwFile, false)
	if err != nil {
		return err
	}
	key, err := pq.LoadKeyFile(*keyFile, pw)
	if err != nil {
		return err
	}
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	to := types.EvidenceAddress
	tx, err := c.SendTx(ctx, key, &to, payload, nil, core.TxIntrinsicGas(payload, &to))
	if err != nil {
		return err
	}
	fmt.Printf("evidence tx %s against %s (height %d, round %d)\n", tx.Hash(), offender, height, round)
	r, err := c.WaitReceipt(ctx, tx.Hash())
	if err != nil {
		return err
	}
	fmt.Printf("included in block %v\n", r["blockNumber"])
	return nil
}
