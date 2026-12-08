package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/wanchain/pure-pq-chain/client"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/p2p"
)

// Genesis for a real network (testnet / mainnet) is assembled without any
// private key leaving its owner:
//
//  1. each validator operator creates a 128f keystore and a node key on
//     their own machine and runs `pqwallet validator-info`, which prints only
//     public data (address, algorithm, public key, node ID);
//  2. the coordinator collects those files and runs `pqwallet genesis
//     --validators a.json,b.json,... --alloc ADDR=AMOUNT ...`;
//  3. everyone checks the printed genesis hash before starting.

// allocFlag collects repeated --alloc ADDRESS=AMOUNT (amount in PQC).
type allocFlag []string

func (a *allocFlag) String() string     { return strings.Join(*a, ",") }
func (a *allocFlag) Set(v string) error { *a = append(*a, v); return nil }

// addAllocs merges --alloc entries and an --alloc-file (JSON object
// {"0xADDRESS": "AMOUNT_PQC", ...}) into alloc. Amounts for the same
// address add up.
func addAllocs(alloc map[common.Address]core.GenesisAccount, flags []string, file string) error {
	add := func(addrS, amountS string) error {
		if !common.IsHexAddress(addrS) {
			return fmt.Errorf("invalid address %q", addrS)
		}
		amount, err := client.ParseCoin(amountS)
		if err != nil {
			return fmt.Errorf("amount for %s: %w", addrS, err)
		}
		addr := common.HexToAddress(addrS)
		sum := new(big.Int).Set(amount)
		if prev, ok := alloc[addr]; ok && prev.Balance != nil {
			sum.Add(sum, (*big.Int)(prev.Balance))
		}
		alloc[addr] = core.GenesisAccount{Balance: (*math.HexOrDecimal256)(sum)}
		return nil
	}
	for _, f := range flags {
		addr, amount, ok := strings.Cut(f, "=")
		if !ok {
			return fmt.Errorf("--alloc %q: want ADDRESS=AMOUNT", f)
		}
		if err := add(strings.TrimSpace(addr), strings.TrimSpace(amount)); err != nil {
			return fmt.Errorf("--alloc: %w", err)
		}
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("%s: want a JSON object {\"0xADDRESS\": \"AMOUNT\"}: %w", file, err)
		}
		for addr, raw := range m {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				s = string(raw) // a bare number
			}
			if err := add(addr, s); err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
		}
	}
	return nil
}

// cmdValidatorInfo prints a validator's public genesis entry. No password is
// needed: the keystore stores the public key in clear.
func cmdValidatorInfo(args []string) error {
	fs := flag.NewFlagSet("validator-info", flag.ExitOnError)
	keyFile := fs.String("key", "", "validator keystore (SLH-DSA-SHAKE-128f)")
	nodeKey := fs.String("nodekey", "", "the validator node's P2P node key file")
	out := fs.String("out", "", "write to this file instead of stdout")
	fs.Parse(args)
	if *keyFile == "" || *nodeKey == "" {
		return errors.New("--key and --nodekey are required")
	}
	data, err := os.ReadFile(*keyFile)
	if err != nil {
		return err
	}
	var ks struct {
		Address   common.Address `json:"address"`
		Alg       string         `json:"alg"`
		PublicKey string         `json:"publicKey"`
	}
	if err := json.Unmarshal(data, &ks); err != nil {
		return fmt.Errorf("%s: %w", *keyFile, err)
	}
	if ks.Alg != pq.AlgSLHDSASHAKE128f.String() {
		return fmt.Errorf("validator keys must be %s (fast signing), %s is %s; create one with: pqwallet new --alg %s",
			pq.AlgSLHDSASHAKE128f, *keyFile, ks.Alg, pq.AlgSLHDSASHAKE128f)
	}
	nk, err := p2p.LoadNodeKey(*nodeKey)
	if err != nil {
		return fmt.Errorf("%s: %w", *nodeKey, err)
	}
	v := core.Validator{Address: ks.Address, Alg: ks.Alg, PubKey: ks.PublicKey, NodeID: nk.Address()}
	if _, err := v.Record(); err != nil { // address must match the public key
		return fmt.Errorf("%s: %w", *keyFile, err)
	}
	enc, _ := json.MarshalIndent(v, "", "  ")
	enc = append(enc, '\n')
	if *out == "" {
		_, err = os.Stdout.Write(enc)
		return err
	}
	if err := os.WriteFile(*out, enc, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "validator %s (node %s) written to %s\n", v.Address, v.NodeID, *out)
	return nil
}

// cmdGenesis assembles a genesis.json from validator-info files and
// allocations, without generating or touching any private key.
func cmdGenesis(args []string) error {
	fs := flag.NewFlagSet("genesis", flag.ExitOnError)
	network := fs.String("network", "", "devnet (chain id 7777), testnet (9999) or mainnet (8888) - required")
	chainID := fs.Uint64("chainid", 0, "chain id (default: the --network's; must match it)")
	vals := fs.String("validators", "", "comma separated validator-info files, in order (the initial block producers)")
	var allocs allocFlag
	fs.Var(&allocs, "alloc", "ADDRESS=AMOUNT: initial balance in PQC (repeatable)")
	allocFile := fs.String("alloc-file", "", `JSON file {"0xADDRESS": "AMOUNT_PQC", ...}`)
	period := fs.Uint64("period", 5, "block period in seconds")
	epoch := fs.Uint64("epoch", core.DefaultEpochLength, "epoch length in blocks")
	gasLimit := fs.Uint64("gas-limit", 30_000_000, "block gas limit")
	minGasS := fs.String("min-gas-price", "1000000000", "minimum gas price in wei")
	bondS := fs.String("bond", "0", "validator bond in PQC (minted for the genesis validators)")
	rewardS := fs.String("epoch-reward", "0", "PQC minted into the reward pool each epoch")
	ts := fs.Int64("timestamp", 0, "genesis time, unix seconds (default: now); fix it so every party gets the same genesis")
	extra := fs.String("extra", "", "free text stored in genesis (e.g. a launch note)")
	out := fs.String("out", "genesis.json", "output file")
	force := fs.Bool("force", false, "overwrite --out if it exists")
	fs.Parse(args)

	if *network == "" {
		return errors.New("--network is required (devnet, testnet or mainnet)")
	}
	netID, err := core.NetworkChainID(*network)
	if err != nil {
		return err
	}
	if *chainID != 0 && *chainID != netID {
		return fmt.Errorf("--chainid %d does not match --network %s (chain id %d)", *chainID, *network, netID)
	}
	if *vals == "" {
		return errors.New("--validators is required: validator-info files of the initial block producers")
	}
	if _, err := os.Stat(*out); err == nil && !*force {
		return fmt.Errorf("%s exists (use --force to overwrite)", *out)
	}
	minGas, ok := new(big.Int).SetString(*minGasS, 10)
	if !ok || minGas.Sign() < 0 {
		return fmt.Errorf("--min-gas-price %q: want a wei amount", *minGasS)
	}
	bond, err := parseCoinOrZero(*bondS)
	if err != nil {
		return fmt.Errorf("--bond: %w", err)
	}
	epochReward, err := parseCoinOrZero(*rewardS)
	if err != nil {
		return fmt.Errorf("--epoch-reward: %w", err)
	}
	if *ts == 0 {
		*ts = time.Now().Unix()
	}
	g := core.Genesis{
		ChainID: netID, Timestamp: uint64(*ts), GasLimit: *gasLimit, BlockPeriod: *period, EpochLength: *epoch,
		MinGasPrice: (*math.HexOrDecimal256)(minGas), Alloc: map[common.Address]core.GenesisAccount{}, ExtraData: *extra,
	}
	if bond.Sign() > 0 || epochReward.Sign() > 0 {
		g.Rewards = &core.RewardParams{ValidatorBond: (*math.HexOrDecimal256)(bond), EpochReward: (*math.HexOrDecimal256)(epochReward)}
	}
	for _, f := range strings.Split(*vals, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var v core.Validator
		if err := json.Unmarshal(data, &v); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if v.Alg != pq.AlgSLHDSASHAKE128f.String() {
			return fmt.Errorf("%s: validator algorithm %s, want %s", f, v.Alg, pq.AlgSLHDSASHAKE128f)
		}
		if (v.NodeID == common.Address{}) {
			return fmt.Errorf("%s: missing nodeId", f)
		}
		g.Validators = append(g.Validators, v)
	}
	if err := addAllocs(g.Alloc, allocs, *allocFile); err != nil {
		return err
	}
	if err := g.Validate(); err != nil { // keys match addresses, no duplicates
		return err
	}
	if err := core.CheckNetworkGenesis(*network, &g); err != nil {
		return err
	}
	hash, err := genesisHash(&g)
	if err != nil {
		return err
	}
	data, _ := json.MarshalIndent(&g, "", "  ")
	if err := os.WriteFile(*out, append(data, '\n'), 0o644); err != nil {
		return err
	}
	total := new(big.Int)
	addrs := make([]string, 0, len(g.Alloc))
	for a, acc := range g.Alloc {
		total.Add(total, (*big.Int)(acc.Balance))
		addrs = append(addrs, a.Hex())
	}
	sort.Strings(addrs)
	fmt.Printf("network:      %s (chain id %d)\nvalidators:   %d (quorum %d)\n", *network, netID, len(g.Validators), len(g.Validators)*2/3+1)
	for i, v := range g.Validators {
		fmt.Printf("  %d  %s  node %s\n", i, v.Address, v.NodeID)
	}
	fmt.Printf("allocations:  %d accounts, %s PQC in total\n", len(g.Alloc), client.FormatCoin(total))
	fmt.Printf("genesis:      %s\ngenesis hash: %s\n", *out, hash.Hex())
	fmt.Println("Give every operator this file; each should check the genesis hash in `pqnode` logs / admin.nodeInfo before going live.")
	return nil
}

// genesisHash builds the genesis block in memory and returns its hash.
func genesisHash(g *core.Genesis) (common.Hash, error) {
	db, err := core.OpenDatabase("")
	if err != nil {
		return common.Hash{}, err
	}
	bc, err := core.NewBlockChain(db, g)
	if err != nil {
		db.Close()
		return common.Hash{}, err
	}
	defer bc.Close()
	return bc.GetBlockByNumber(0).Hash(), nil
}
