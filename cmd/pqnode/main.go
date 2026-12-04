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

	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/node"
)

func main() {
	var (
		datadir  = flag.String("datadir", "./pqdata", "data directory")
		genesis  = flag.String("genesis", "genesis.json", "genesis file")
		keyFile  = flag.String("validator-key", "", "validator keystore file (enables block production)")
		pwFile   = flag.String("password-file", "", "file holding the keystore password (or env PQ_PASSWORD)")
		httpAddr = flag.String("http", "127.0.0.1:8545", "JSON-RPC listen address (empty to disable)")
		verbose  = flag.Bool("v", false, "debug logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if err := run(log, *datadir, *genesis, *keyFile, *pwFile, *httpAddr); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, datadir, genesisPath, keyFile, pwFile, httpAddr string) error {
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
	n, err := node.New(node.Config{DataDir: datadir, Genesis: g, ValidatorKey: key, HTTPAddr: httpAddr, Logger: log})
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
