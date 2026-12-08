// Command pqwallet manages SLH-DSA keys and sends native coin transfers.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/wanchain/pure-pq-chain/client"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/p2p"
)

const usage = `pqwallet - PQ-Chain wallet (SLH-DSA, hash-based signatures)

Commands:
  new       create an encrypted keystore          --dir DIR [--alg NAME] [--password-file F]
  address   print the address of a keystore       --key FILE
  balance   show balance                           --rpc URL ADDRESS
  transfer  send coins                             --rpc URL --key FILE --to ADDR --value AMOUNT [--gasprice WEI] [--wait]
  receipt   show a transaction receipt             --rpc URL TXHASH
  info      show chain info                        --rpc URL
  init      create a network: validator/user keys + genesis
            --out DIR [--network devnet|testnet|mainnet] [--validators N] [--accounts M] [--period S] [--chainid ID]
            [--alloc ADDRESS=AMOUNT ...] [--alloc-file F]   (generates all keys locally: for devnets and rehearsals)
            ("devnet" is an alias of init, kept for old scripts)
  validator-info  public genesis entry of a validator --key VALIDATOR.json --nodekey FILE [--out FILE]
  genesis   assemble a genesis from validator-info files (testnet / mainnet; no private keys involved)
            --network testnet|mainnet --validators v0.json,v1.json,... [--alloc ADDRESS=AMOUNT ...] [--alloc-file F]
            [--period S] [--epoch N] [--bond PQC] [--epoch-reward PQC] [--timestamp UNIX] [--out genesis.json]
  deploy    deploy a solc artifact                --artifact X.json [--args '["a",1]'] --key FILE
  token     ERC-20 tokens:
              token deploy   --name N --symbol S --supply 1000000 --key FILE
              token factory  --key FILE                       (deploy a TokenFactory)
              token create   --factory ADDR --name N --symbol S --supply 1000 --key FILE
              token transfer --token ADDR --to ADDR --amount 1.5 --key FILE
              token balance  --token ADDR HOLDER
              token info     --token ADDR
  validator-status  bonds, jail, participation, rewards  --rpc URL
  evidence-submit   submit double-sign evidence          --rpc URL --file evidence.json --key FUNDED.json
  nodekey   create a P2P node identity key         --out FILE
  psk       create a P2P pre-shared key            --out FILE
  valset-propose  propose adding/removing a validator  --rpc URL --op add --key NEWVAL.json --node-id ID | --op remove --address ADDR
  valset-sign     approve a change (current validator) --change change.json --key VALIDATOR.json
  valset-submit   submit an approved change            --rpc URL --change change.json --key FUNDED.json [--wait]

Passwords come from --password-file, else env PQ_PASSWORD, else a prompt.
Algorithms: SLH-DSA-SHAKE-128s (default, users), SLH-DSA-SHAKE-128f (validators).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmds := map[string]func([]string) error{
		"new": cmdNew, "address": cmdAddress, "balance": cmdBalance, "transfer": cmdTransfer,
		"receipt": cmdReceipt, "info": cmdInfo, "init": cmdInit, "devnet": cmdInit, "genesis": cmdGenesis, "validator-info": cmdValidatorInfo,
		"nodekey": cmdNodeKey, "psk": cmdPSK,
		"deploy": cmdDeploy, "token": cmdToken,
		"validator-status": cmdValidatorStatus, "evidence-submit": cmdEvidenceSubmit,
		"valset-propose": cmdValsetPropose, "valset-sign": cmdValsetSign, "valset-submit": cmdValsetSubmit,
	}
	f, ok := cmds[os.Args[1]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := f(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func password(file string, confirm bool) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	if pw, ok := os.LookupEnv("PQ_PASSWORD"); ok {
		return pw, nil
	}
	fmt.Fprint(os.Stderr, "Password: ")
	r := bufio.NewReader(os.Stdin)
	pw, _ := r.ReadString('\n')
	pw = strings.TrimRight(pw, "\r\n")
	if confirm {
		fmt.Fprint(os.Stderr, "Repeat password: ")
		pw2, _ := r.ReadString('\n')
		if strings.TrimRight(pw2, "\r\n") != pw {
			return "", fmt.Errorf("passwords do not match")
		}
	}
	return pw, nil
}

func writeKey(dir string, k *pq.PrivateKey, pw string, kdf pq.KDFParams) (string, error) {
	data, err := pq.EncryptKey(k, pw, kdf)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("UTC--%s--%s.json", time.Now().UTC().Format("2006-01-02T15-04-05"), strings.ToLower(k.Address().Hex()[2:])))
	return path, os.WriteFile(path, data, 0o600)
}

func cmdNew(args []string) error {
	fs := flag.NewFlagSet("new", flag.ExitOnError)
	dir := fs.String("dir", "./keystore", "keystore directory")
	algName := fs.String("alg", pq.Default.String(), "signature parameter set")
	pwFile := fs.String("password-file", "", "password file")
	fs.Parse(args)
	alg, err := pq.AlgByName(*algName)
	if err != nil {
		return err
	}
	pw, err := password(*pwFile, true)
	if err != nil {
		return err
	}
	k, err := pq.GenerateKey(alg)
	if err != nil {
		return err
	}
	path, err := writeKey(*dir, k, pw, pq.StandardKDF)
	if err != nil {
		return err
	}
	fmt.Printf("address: %s\nalg:     %s\nkeyfile: %s\n", k.Address(), alg, path)
	return nil
}

func cmdAddress(args []string) error {
	fs := flag.NewFlagSet("address", flag.ExitOnError)
	key := fs.String("key", "", "keystore file")
	fs.Parse(args)
	data, err := os.ReadFile(*key)
	if err != nil {
		return err
	}
	a, err := pq.KeyFileAddress(data)
	if err != nil {
		return err
	}
	fmt.Println(a)
	return nil
}

func dial(url string) (*client.Client, context.Context, context.CancelFunc, error) {
	c, err := client.Dial(url)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	return c, ctx, cancel, nil
}

func cmdBalance(args []string) error {
	fs := flag.NewFlagSet("balance", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	fs.Parse(args)
	if fs.NArg() != 1 || !common.IsHexAddress(fs.Arg(0)) {
		return fmt.Errorf("usage: balance --rpc URL ADDRESS")
	}
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	bal, err := c.Balance(ctx, common.HexToAddress(fs.Arg(0)))
	if err != nil {
		return err
	}
	fmt.Printf("%s PQC (%s wei)\n", client.FormatCoin(bal), bal)
	return nil
}

func cmdTransfer(args []string) error {
	fs := flag.NewFlagSet("transfer", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	keyFile := fs.String("key", "", "sender keystore file")
	pwFile := fs.String("password-file", "", "password file")
	toS := fs.String("to", "", "recipient address")
	valS := fs.String("value", "", "amount in PQC (decimal, 18 decimals)")
	gpS := fs.String("gasprice", "", "gas price in wei (default: node eth_gasPrice)")
	wait := fs.Bool("wait", false, "wait for the receipt")
	fs.Parse(args)
	if !common.IsHexAddress(*toS) {
		return fmt.Errorf("--to must be an address")
	}
	value, err := client.ParseCoin(*valS)
	if err != nil {
		return err
	}
	var gp *big.Int
	if *gpS != "" {
		var ok bool
		if gp, ok = new(big.Int).SetString(*gpS, 10); !ok {
			return fmt.Errorf("bad --gasprice")
		}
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
	start := time.Now()
	tx, err := c.Transfer(ctx, key, common.HexToAddress(*toS), value, gp)
	if err != nil {
		return err
	}
	fmt.Printf("tx:   %s\nfrom: %s\nsig:  %s, %d bytes, signed+sent in %s\n", tx.Hash(), key.Address(), key.Alg(), len(tx.Signature()), time.Since(start).Round(time.Millisecond))
	if *wait {
		r, err := c.WaitReceipt(ctx, tx.Hash())
		if err != nil {
			return err
		}
		fmt.Printf("mined in block %v, status %v\n", r["blockNumber"], r["status"])
	}
	return nil
}

func cmdReceipt(args []string) error {
	fs := flag.NewFlagSet("receipt", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: receipt --rpc URL TXHASH")
	}
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	r, err := c.Receipt(ctx, common.HexToHash(fs.Arg(0)))
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(r, "", "  ")
	fmt.Println(string(out))
	return nil
}

func cmdInfo(args []string) error {
	fs := flag.NewFlagSet("info", flag.ExitOnError)
	url := fs.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	fs.Parse(args)
	c, ctx, cancel, err := dial(*url)
	if err != nil {
		return err
	}
	defer cancel()
	var info map[string]interface{}
	if err := c.Call(ctx, &info, "pq_chainInfo"); err != nil {
		return err
	}
	n, _ := c.BlockNumber(ctx)
	info["head"] = n
	out, _ := json.MarshalIndent(info, "", "  ")
	fmt.Println(string(out))
	return nil
}

// cmdInit (alias "devnet") creates a ready-to-run network for --network:
// validator keys (128f, fast signing), user keys (128s), a password file and
// genesis.json.
func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	out := fs.String("out", "./devnet", "output directory")
	nVal := fs.Int("validators", 1, "number of validators")
	nAcc := fs.Int("accounts", 3, "number of funded user accounts")
	network := fs.String("network", "devnet", "network the genesis is for: devnet (chain id 7777), testnet (9999) or mainnet (8888)")
	chainID := fs.Uint64("chainid", 0, "chain id (default: the --network's; must match it when both are given)")
	period := fs.Uint64("period", 5, "block period in seconds")
	epoch := fs.Uint64("epoch", core.DefaultEpochLength, "epoch length in blocks (validator changes apply at epoch ends)")
	bondS := fs.String("bond", "0", "validator bond in PQC (minted for genesis validators; required to add one)")
	rewardS := fs.String("epoch-reward", "0", "PQC minted into the reward pool each epoch")
	var allocs allocFlag
	fs.Var(&allocs, "alloc", "ADDRESS=AMOUNT: also fund this address with AMOUNT PQC (repeatable)")
	allocFile := fs.String("alloc-file", "", `JSON file {"0xADDRESS": "AMOUNT_PQC", ...} of extra balances`)
	fs.Parse(args)
	netID, err := core.NetworkChainID(*network)
	if err != nil {
		return err
	}
	if *chainID == 0 {
		*chainID = netID
	} else if *chainID != netID {
		return fmt.Errorf("--chainid %d does not match --network %s (chain id %d)", *chainID, *network, netID)
	}
	bond, err := parseCoinOrZero(*bondS)
	if err != nil {
		return fmt.Errorf("--bond: %w", err)
	}
	epochReward, err := parseCoinOrZero(*rewardS)
	if err != nil {
		return fmt.Errorf("--epoch-reward: %w", err)
	}
	if _, err := os.Stat(filepath.Join(*out, "genesis.json")); err == nil {
		return fmt.Errorf("%s already contains a genesis.json", *out)
	}
	// Reject bad parameters before any key is generated or written.
	if *period == 0 {
		return errors.New("--period must be >= 1")
	}
	if *nVal < 1 || *nVal > core.MaxValidators {
		return fmt.Errorf("--validators must be 1..%d", core.MaxValidators)
	}
	rp := &core.RewardParams{ValidatorBond: (*math.HexOrDecimal256)(bond), EpochReward: (*math.HexOrDecimal256)(epochReward)}
	if err := rp.Check(); err != nil {
		return err
	}
	if strings.EqualFold(*network, "mainnet") && bond.Sign() == 0 {
		return errors.New("mainnet requires a validator bond: pass --bond (PQC)")
	}
	pwb := make([]byte, 16)
	rand.Read(pwb)
	pw := hex.EncodeToString(pwb)
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, "password.txt"), []byte(pw+"\n"), 0o600); err != nil {
		return err
	}
	g := core.Genesis{
		ChainID: *chainID, Timestamp: uint64(time.Now().Unix()), GasLimit: 30_000_000, BlockPeriod: *period, EpochLength: *epoch,
		MinGasPrice: (*math.HexOrDecimal256)(big.NewInt(1e9)),
		Alloc:       map[common.Address]core.GenesisAccount{},
	}
	if bond.Sign() > 0 || epochReward.Sign() > 0 {
		g.Rewards = rp
	}
	for i := 0; i < *nVal; i++ {
		k, err := pq.GenerateKey(pq.AlgSLHDSASHAKE128f)
		if err != nil {
			return err
		}
		path, err := writeKey(filepath.Join(*out, fmt.Sprintf("validator%d", i)), k, pw, pq.StandardKDF)
		if err != nil {
			return err
		}
		nk, err := pq.GenerateKey(p2p.NodeKeyAlg)
		if err != nil {
			return err
		}
		if err := p2p.SaveNodeKey(filepath.Join(*out, fmt.Sprintf("validator%d", i), "nodekey"), nk); err != nil {
			return err
		}
		pub := k.Public()
		g.Validators = append(g.Validators, core.Validator{Address: k.Address(), Alg: pub.Alg.String(),
			PubKey: hex.EncodeToString(pub.Bytes), NodeID: nk.Address()})
		fmt.Printf("validator %d: %s  node id %s  (%s)\n", i, k.Address(), nk.Address(), path)
	}
	fund, _ := new(big.Int).SetString("1000000000000000000000000", 10) // 1,000,000 PQC
	for i := 0; i < *nAcc; i++ {
		k, err := pq.GenerateKey(pq.Default)
		if err != nil {
			return err
		}
		path, err := writeKey(filepath.Join(*out, "keystore"), k, pw, pq.StandardKDF)
		if err != nil {
			return err
		}
		g.Alloc[k.Address()] = core.GenesisAccount{Balance: (*math.HexOrDecimal256)(fund)}
		fmt.Printf("account %d:   %s  (%s)\n", i, k.Address(), path)
	}
	if err := addAllocs(g.Alloc, allocs, *allocFile); err != nil {
		return err
	}
	for _, a := range allocs {
		fmt.Printf("alloc:       %s PQC\n", strings.Replace(a, "=", " ", 1))
	}
	if err := g.Validate(); err != nil { // the same check pqnode runs on load
		return err
	}
	if err := core.CheckNetworkGenesis(*network, &g); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(&g, "", "  ")
	if err := os.WriteFile(filepath.Join(*out, "genesis.json"), data, 0o644); err != nil {
		return err
	}
	// P2P: node IDs are in genesis (the trusted allowlist comes from the
	// chain); the PSK encrypts validator links and is distributed out of band.
	if err := writePSK(filepath.Join(*out, "psk.txt")); err != nil {
		return err
	}
	fmt.Printf("psk:         %s\n", filepath.Join(*out, "psk.txt"))
	fmt.Printf("genesis:     %s\npassword:    %s\n", filepath.Join(*out, "genesis.json"), filepath.Join(*out, "password.txt"))
	return nil
}

func writePSK(path string) error {
	b := make([]byte, p2p.PSKSize)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(hex.EncodeToString(b)+"\n"), 0o600)
}

func cmdNodeKey(args []string) error {
	fs := flag.NewFlagSet("nodekey", flag.ExitOnError)
	out := fs.String("out", "nodekey", "output file")
	fs.Parse(args)
	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("%s exists", *out)
	}
	k, err := pq.GenerateKey(p2p.NodeKeyAlg)
	if err != nil {
		return err
	}
	if err := p2p.SaveNodeKey(*out, k); err != nil {
		return err
	}
	fmt.Printf("node id: %s\nfile:    %s\n", k.Address(), *out)
	return nil
}

func cmdPSK(args []string) error {
	fs := flag.NewFlagSet("psk", flag.ExitOnError)
	out := fs.String("out", "psk.txt", "output file")
	fs.Parse(args)
	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("%s exists", *out)
	}
	if err := writePSK(*out); err != nil {
		return err
	}
	fmt.Println("psk written to", *out, "- distribute it to trusted nodes out of band")
	return nil
}

func parseCoinOrZero(s string) (*big.Int, error) {
	if s == "" || s == "0" {
		return new(big.Int), nil
	}
	return client.ParseCoin(s)
}
