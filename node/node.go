// Package node wires chain, pool, producer and RPC into a running node.
package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/wanchain/pure-pq-chain/consensus"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/p2p"
	"github.com/wanchain/pure-pq-chain/rpcapi"
	"github.com/wanchain/pure-pq-chain/txpool"
)

type Config struct {
	DataDir      string // "" = in-memory
	Genesis      *core.Genesis
	ValidatorKey *pq.PrivateKey // nil = non-producing node
	HTTPAddr     string         // "" = no RPC
	Logger       *slog.Logger
	P2P          *p2p.Config // nil = no networking (NodeKey/Logger filled in if empty)

	// HistoryRetention: 0 = archive node (keep every block); otherwise keep
	// only the newest N blocks' bodies, receipts, tx lookups and certificates.
	HistoryRetention uint64
}

type Node struct {
	cfg    Config
	Chain  *core.BlockChain
	Pool   *txpool.Pool
	P2P    *p2p.Server
	Engine *consensus.Engine
	rpc    *rpc.Server
	http   *http.Server
	ln     net.Listener
	cancel context.CancelFunc
	done   chan struct{}
}

func New(cfg Config) (*Node, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	dbPath := ""
	if cfg.DataDir != "" {
		dbPath = cfg.DataDir + "/chaindata"
	}
	db, err := core.OpenDatabase(dbPath)
	if err != nil {
		return nil, err
	}
	chain, err := core.NewBlockChain(db, cfg.Genesis)
	if err != nil {
		db.Close()
		return nil, err
	}
	if k := cfg.ValidatorKey; k != nil {
		// A validator added by an on-chain change is not in the set of the
		// local head until the node has synced past that epoch; the engine
		// signs only at heights where the key is a member, so just warn.
		if cur := chain.CurrentValidators(); cur == nil || !cur.Contains(k.Address()) {
			cfg.Logger.Warn("validator key is not in the current validator set yet; will participate once synced to an epoch that includes it",
				"validator", k.Address(), "head", chain.CurrentBlock().Number())
		} else if r, _ := cur.Get(k.Address()); r.Alg != uint8(k.Alg()) {
			chain.Close()
			return nil, errors.New("validator key algorithm does not match the registered key")
		}
	}
	if err := chain.SetHistoryRetention(cfg.HistoryRetention); err != nil {
		chain.Close()
		return nil, err
	}
	n := &Node{cfg: cfg, Chain: chain, Pool: txpool.New(chain), done: make(chan struct{})}
	if cfg.P2P != nil {
		pc := *cfg.P2P
		if pc.Logger == nil {
			pc.Logger = cfg.Logger
		}
		if pc.NodeKey == nil {
			path := ""
			if cfg.DataDir != "" {
				path = cfg.DataDir + "/nodekey"
			}
			var err error
			if path == "" {
				pc.NodeKey, err = pq.GenerateKey(p2p.NodeKeyAlg)
			} else {
				pc.NodeKey, err = p2p.LoadOrCreateNodeKey(path)
			}
			if err != nil {
				chain.Close()
				return nil, err
			}
		}
		n.P2P = p2p.NewServer(pc, chain, n.Pool)
	}
	return n, nil
}

// Start launches RPC and (if a validator) block production.
func (n *Node) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel = cancel
	if n.cfg.HTTPAddr != "" {
		srv, err := rpcapi.NewServer(&rpcapi.Backend{Chain: n.Chain, Pool: n.Pool, Engine: engineStatus{n}})
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", n.cfg.HTTPAddr)
		if err != nil {
			return err
		}
		n.rpc, n.ln = srv, ln
		n.http = &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
		go n.http.Serve(ln)
		n.cfg.Logger.Info("JSON-RPC listening", "addr", ln.Addr().String())
	}
	if n.P2P != nil {
		if err := n.P2P.Start(); err != nil {
			return err
		}
	}
	head := n.Chain.CurrentBlock()
	mode := "archive"
	if r := n.Chain.HistoryRetention(); r > 0 {
		mode = fmt.Sprintf("pruned (keeps newest %d blocks)", r)
	}
	n.cfg.Logger.Info("chain loaded", "chainId", n.Chain.Config().ChainID, "head", head.Number(), "hash", head.Hash().TerminalString(),
		"mode", mode, "oldestBlockStored", n.Chain.OldestAvailable())
	if n.cfg.ValidatorKey != nil {
		statePath := ""
		if n.cfg.DataDir != "" {
			statePath = n.cfg.DataDir + "/signstate.json"
		}
		signer, err := consensus.NewSigner(n.cfg.ValidatorKey, n.Chain.Config().ChainID, statePath)
		if err != nil {
			return err
		}
		ecfg := consensus.Config{Chain: n.Chain, Pool: n.Pool, Signer: signer, Logger: n.cfg.Logger}
		if n.P2P != nil {
			ecfg.Broadcast = n.P2P.BroadcastConsensus
		}
		n.Engine = consensus.New(ecfg)
		if n.P2P != nil {
			n.P2P.SetConsensus(n.Engine)
		}
		vs := n.Chain.CurrentValidators()
		n.cfg.Logger.Info("BFT validator enabled", "validator", n.cfg.ValidatorKey.Address(), "alg", n.cfg.ValidatorKey.Alg(),
			"validators", vs.Size(), "quorum", vs.Quorum())
		go func() { n.Engine.Run(ctx); close(n.done) }()
	} else {
		close(n.done)
	}
	return nil
}

// HTTPEndpoint returns the RPC URL (after Start).
func (n *Node) HTTPEndpoint() string {
	if n.ln == nil {
		return ""
	}
	return "http://" + n.ln.Addr().String()
}

// Stop shuts everything down and closes the database.
func (n *Node) Stop() {
	if n.cancel != nil {
		n.cancel()
		<-n.done
	}
	if n.P2P != nil {
		n.P2P.Stop()
	}
	if n.http != nil {
		ctx, c := context.WithTimeout(context.Background(), 3*time.Second)
		n.http.Shutdown(ctx)
		c()
		n.rpc.Stop()
	}
	n.Chain.Close()
}

// engineStatus lets RPC see the engine, which is created after the RPC server.
type engineStatus struct{ n *Node }

func (e engineStatus) Status() consensus.Status {
	if e.n.Engine == nil {
		return consensus.Status{}
	}
	return e.n.Engine.Status()
}
