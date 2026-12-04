// Package node wires chain, pool, producer and RPC into a running node.
package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/miner"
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
}

type Node struct {
	cfg    Config
	Chain  *core.BlockChain
	Pool   *txpool.Pool
	P2P    *p2p.Server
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
		reg, ok := chain.Config().ValKeys[k.Address()]
		if !ok || reg.Alg != k.Alg() {
			chain.Close()
			return nil, errors.New("validator key is not in the genesis validator set")
		}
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
		srv, err := rpcapi.NewServer(&rpcapi.Backend{Chain: n.Chain, Pool: n.Pool})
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
	n.cfg.Logger.Info("chain loaded", "chainId", n.Chain.Config().ChainID, "head", head.Number(), "hash", head.Hash().TerminalString())
	if n.cfg.ValidatorKey != nil {
		p := miner.New(n.Chain, n.Pool, n.cfg.ValidatorKey, n.cfg.Logger)
		n.cfg.Logger.Info("block production enabled", "validator", n.cfg.ValidatorKey.Address(), "alg", n.cfg.ValidatorKey.Alg())
		go func() { p.Run(ctx); close(n.done) }()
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
