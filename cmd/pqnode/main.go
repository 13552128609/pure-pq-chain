// Command pqnode runs a PQ-Chain node (validator or RPC-only).
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/node"
	"github.com/wanchain/pure-pq-chain/p2p"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "attach" {
		os.Exit(attach(os.Args[2:]))
	}
	var (
		datadir  = flag.String("datadir", "./pqdata", "data directory")
		genesis  = flag.String("genesis", "genesis.json", "genesis file")
		network  = flag.String("network", "", "refuse to start unless the genesis is for this network: devnet (chain id 7777), testnet (9999) or mainnet (8888)")
		keyFile  = flag.String("validator-key", "", "validator keystore file (enables block production)")
		pwFile   = flag.String("password-file", "", "file holding the keystore password (or env PQ_PASSWORD)")
		httpAddr = flag.String("http", "127.0.0.1:8545", "JSON-RPC listen address (empty to disable)")
		p2pAddr  = flag.String("p2p", "0.0.0.0:30333", "P2P listen address (\"none\" disables networking)")
		peers    = flag.String("peers", "", "static peers: host:port (public) or 0xNODEID@host:port (trusted, needs --psk-file)")
		pskFile  = flag.String("psk-file", "", "pre-shared key file (32 bytes hex) enabling trusted links")
		trusted  = flag.String("trusted-ids", "", "extra node IDs allowed to connect over trusted links (comma separated)")
		nodeKey  = flag.String("nodekey", "", "node identity key file (default <datadir>/nodekey, created if missing)")
		mode     = flag.String("mode", "archive", "storage mode: \"archive\" keeps every block; \"pruned\" keeps only recent history (for validators)")
		histDays = flag.Float64("history-days", 90, "pruned mode: days of block history to keep (converted with the genesis block period)")
		histBlks = flag.Uint64("history-blocks", 0, "pruned mode: number of recent blocks to keep (overrides --history-days)")
		ipcPath  = flag.String("ipcpath", "", "IPC socket for `pqnode attach` and admin_* (default <datadir>/"+ipcName+")")
		noIPC    = flag.Bool("ipcdisable", false, "do not open the IPC endpoint")
		rpcTO    = flag.Duration("rpc-timeout", node.DefaultRPCTimeout, "HTTP JSON-RPC: abort a request (eth_call, eth_getLogs, ...) after this long")
		rpcBatch = flag.Int("rpc-batch-limit", node.DefaultRPCBatchLimit, "HTTP JSON-RPC: max calls in one batch request")
		rpcRate  = flag.Float64("rpc-rate", node.DefaultRPCRate, "HTTP JSON-RPC: calls per second allowed per client IP (batch = one per call; loopback exempt; 0 disables)")
		rpcBurst = flag.Int("rpc-burst", node.DefaultRPCBurst, "HTTP JSON-RPC: calls a client IP may make at once before --rpc-rate applies")
		verbose  = flag.Bool("v", false, "debug logging")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage:\n  pqnode [flags]                 run a node\n  pqnode attach [endpoint]       open a JavaScript console on a running node (see pqnode attach -h)\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	ipc := *ipcPath
	if ipc == "" && !*noIPC {
		ipc = filepath.Join(*datadir, ipcName)
	}
	if *noIPC {
		ipc = ""
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	var pc *p2p.Config
	if *p2pAddr != "none" {
		var err error
		if pc, err = p2pConfig(*p2pAddr, *peers, *pskFile, *trusted, *nodeKey); err != nil {
			log.Error("bad p2p config", "err", err)
			os.Exit(1)
		}
	}
	hist := histOpts{mode: *mode, days: *histDays, blocks: *histBlks}
	if err := run(log, *network, *datadir, *genesis, *keyFile, *pwFile, *httpAddr, ipc, pc, hist, *rpcTO, *rpcBatch, *rpcRate, *rpcBurst); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func p2pConfig(listen, peers, pskFile, trusted, nodeKey string) (*p2p.Config, error) {
	pc := &p2p.Config{ListenAddr: listen}
	sp, err := p2p.ParsePeers(peers)
	if err != nil {
		return nil, err
	}
	pc.StaticPeers = sp
	if pskFile != "" {
		b, err := os.ReadFile(pskFile)
		if err != nil {
			return nil, err
		}
		if pc.PSK, err = p2p.ParsePSK(string(b)); err != nil {
			return nil, err
		}
	}
	for _, id := range strings.Split(trusted, ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if !common.IsHexAddress(id) {
			return nil, fmt.Errorf("bad trusted id %q", id)
		}
		pc.TrustedIDs = append(pc.TrustedIDs, common.HexToAddress(id))
	}
	for _, s := range sp {
		if s.Trusted && pc.PSK == nil {
			return nil, fmt.Errorf("trusted peer %s requires --psk-file", s.Addr)
		}
	}
	if nodeKey != "" {
		k, err := p2p.LoadOrCreateNodeKey(nodeKey)
		if err != nil {
			return nil, err
		}
		pc.NodeKey = k
	}
	return pc, nil
}

type histOpts struct {
	mode   string
	days   float64
	blocks uint64
}

// retention converts the storage-mode flags into a block count (0 = archive).
func (h histOpts) retention(blockPeriod uint64) (uint64, error) {
	switch h.mode {
	case "archive":
		return 0, nil
	case "pruned":
		n := h.blocks
		if n == 0 {
			if h.days <= 0 {
				return 0, fmt.Errorf("--history-days must be > 0")
			}
			n = uint64(h.days * 86400 / float64(blockPeriod))
		}
		if n < core.MinHistoryRetention {
			return 0, fmt.Errorf("pruned mode must keep at least %d blocks (%.1f hours at %d s/block)",
				core.MinHistoryRetention, float64(core.MinHistoryRetention*blockPeriod)/3600, blockPeriod)
		}
		return n, nil
	}
	return 0, fmt.Errorf("--mode must be archive or pruned")
}

func run(log *slog.Logger, network, datadir, genesisPath, keyFile, pwFile, httpAddr, ipcPath string, pc *p2p.Config, hist histOpts, rpcTimeout time.Duration, rpcBatch int, rpcRate float64, rpcBurst int) error {
	g, err := core.LoadGenesis(genesisPath)
	if err != nil {
		return err
	}
	if network != "" {
		if err := core.CheckNetwork(network, g.ChainID); err != nil {
			return fmt.Errorf("%s: %w", genesisPath, err)
		}
	}
	retention, err := hist.retention(g.Config().BlockPeriod)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(datadir, 0o700); err != nil {
		return err
	}
	var key *pq.PrivateKey
	if keyFile != "" {
		pw, err := password(pwFile)
		if err != nil {
			return err
		}
		if key, err = pq.LoadKeyFile(keyFile, pw); err != nil {
			return fmt.Errorf("load validator key: %w", err)
		}
	}
	n, err := node.New(node.Config{DataDir: datadir, Genesis: g, ValidatorKey: key, HTTPAddr: httpAddr, IPCPath: ipcPath, RPCTimeout: rpcTimeout, RPCBatchLimit: rpcBatch, RPCRate: rpcRateOpt(rpcRate), RPCBurst: rpcBurst, Logger: log, P2P: pc,
		HistoryRetention: retention})
	if err != nil {
		return err
	}
	if err := n.Start(); err != nil {
		n.Stop()
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Info("shutting down")
	n.Stop()
	return nil
}

func password(file string) (string, error) {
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
	return "", fmt.Errorf("validator key needs --password-file or PQ_PASSWORD")
}

// rpcRateOpt maps the --rpc-rate flag (0 = off) to node.Config.RPCRate (0 = default, < 0 = off).
func rpcRateOpt(r float64) float64 {
	if r <= 0 {
		return -1
	}
	return r
}
