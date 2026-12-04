// Command pqnode runs a PQ-Chain node (validator or RPC-only).
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/node"
	"github.com/wanchain/pure-pq-chain/p2p"
)

func main() {
	var (
		datadir  = flag.String("datadir", "./pqdata", "data directory")
		genesis  = flag.String("genesis", "genesis.json", "genesis file")
		keyFile  = flag.String("validator-key", "", "validator keystore file (enables block production)")
		pwFile   = flag.String("password-file", "", "file holding the keystore password (or env PQ_PASSWORD)")
		httpAddr = flag.String("http", "127.0.0.1:8545", "JSON-RPC listen address (empty to disable)")
		p2pAddr  = flag.String("p2p", "0.0.0.0:30333", "P2P listen address (\"none\" disables networking)")
		peers    = flag.String("peers", "", "static peers: host:port (public) or 0xNODEID@host:port (trusted, needs --psk-file)")
		pskFile  = flag.String("psk-file", "", "pre-shared key file (32 bytes hex) enabling trusted links")
		trusted  = flag.String("trusted-ids", "", "extra node IDs allowed to connect over trusted links (comma separated)")
		nodeKey  = flag.String("nodekey", "", "node identity key file (default <datadir>/nodekey, created if missing)")
		verbose  = flag.Bool("v", false, "debug logging")
	)
	flag.Parse()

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
	if err := run(log, *datadir, *genesis, *keyFile, *pwFile, *httpAddr, pc); err != nil {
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

func run(log *slog.Logger, datadir, genesisPath, keyFile, pwFile, httpAddr string, pc *p2p.Config) error {
	g, err := core.LoadGenesis(genesisPath)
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
	n, err := node.New(node.Config{DataDir: datadir, Genesis: g, ValidatorKey: key, HTTPAddr: httpAddr, Logger: log, P2P: pc})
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
