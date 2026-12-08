// Package node wires chain, pool, producer and RPC into a running node.
package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"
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
	IPCPath      string         // "" = no IPC endpoint; serves eth/net/web3/pq plus admin_*
	Logger       *slog.Logger
	P2P          *p2p.Config // nil = no networking (NodeKey/Logger filled in if empty)

	// RPC limits for the HTTP endpoint (0 = default). A request running
	// longer than RPCTimeout is answered with a timeout error and its
	// eth_call / eth_estimateGas / eth_getLogs work is aborted.
	RPCTimeout    time.Duration // default 10s
	RPCBatchLimit int           // max calls in one batch request, default 100
	// Per-client-IP rate limit on the HTTP endpoint (loopback exempt, see
	// rpcapi.RateLimiter). RPCRate < 0 disables it; 0 = default.
	RPCRate  float64 // calls per second per IP, default 50
	RPCBurst int     // bucket size, default 200

	// HistoryRetention: 0 = archive node (keep every block); otherwise keep
	// only the newest N blocks' bodies, receipts, tx lookups and certificates.
	HistoryRetention uint64
}

const (
	DefaultRPCTimeout     = 10 * time.Second
	DefaultRPCBatchLimit  = 100
	RPCBatchResponseLimit = 25 << 20 // bytes across one batch's responses
	DefaultRPCRate        = 50       // calls per second per client IP
	DefaultRPCBurst       = 200
)

type Node struct {
	cfg    Config
	Chain  *core.BlockChain
	Pool   *txpool.Pool
	P2P    *p2p.Server
	Engine *consensus.Engine
	rpc    *rpc.Server
	http   *http.Server
	ln     net.Listener
	ipc    *rpc.Server
	ipcLn  net.Listener
	cancel context.CancelFunc
	done   chan struct{} // closed when the engine loop returns
	// engineRunning is set once Start has launched the engine loop.
	engineRunning bool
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
		timeout, batch := n.cfg.RPCTimeout, n.cfg.RPCBatchLimit
		if timeout <= 0 {
			timeout = DefaultRPCTimeout
		}
		if batch <= 0 {
			batch = DefaultRPCBatchLimit
		}
		srv.SetBatchLimits(batch, RPCBatchResponseLimit)
		ln, err := net.Listen("tcp", n.cfg.HTTPAddr)
		if err != nil {
			return err
		}
		n.rpc, n.ln = srv, ln
		// WriteTimeout also sets the per-request deadline inside geth's rpc
		// server (it answers 100 ms before it with a timeout error).
		rate, burst := n.cfg.RPCRate, n.cfg.RPCBurst
		if rate == 0 {
			rate = DefaultRPCRate
		}
		if burst <= 0 {
			burst = DefaultRPCBurst
		}
		n.http = &http.Server{Handler: rpcapi.NewRateLimiter(rate, burst).Wrap(srv), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
			WriteTimeout: timeout + 100*time.Millisecond, IdleTimeout: 2 * time.Minute}
		go n.http.Serve(ln)
		n.cfg.Logger.Info("JSON-RPC listening", "addr", ln.Addr().String())
	}
	// The consensus engine is created and attached BEFORE the P2P server
	// starts, so consensus messages that arrive right after start-up reach
	// it (it starts running at the end of Start).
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
	if n.cfg.IPCPath != "" {
		if err := n.startIPC(mode); err != nil {
			return err
		}
	}
	network := core.NetworkName(n.Chain.Config().ChainID.Uint64())
	if network == "" {
		network = "custom"
	}
	n.cfg.Logger.Info("chain loaded", "network", network, "chainId", n.Chain.Config().ChainID, "genesis", n.Chain.GetBlockByNumber(0).Hash(), "head", head.Number(), "hash", head.Hash().TerminalString(),
		"mode", mode, "oldestBlockStored", n.Chain.OldestAvailable())
	if n.Engine != nil {
		vs := n.Chain.CurrentValidators()
		n.cfg.Logger.Info("BFT validator enabled", "validator", n.cfg.ValidatorKey.Address(), "alg", n.cfg.ValidatorKey.Alg(),
			"validators", vs.Size(), "quorum", vs.Quorum())
		n.engineRunning = true
		go func() { n.Engine.Run(ctx); close(n.done) }()
	}
	return nil
}

// clearStaleSocket makes path free for a new unix socket. A socket left by
// an unclean exit (nobody listening) is removed; anything else at that path -
// a live socket, a regular file, a directory, a symlink - is an error and is
// never deleted.
func clearStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("IPC path %s exists and is not a socket (set --ipcpath to another path)", path)
	}
	if c, err := net.Dial("unix", path); err == nil {
		c.Close()
		return fmt.Errorf("IPC endpoint %s is in use by another node", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove stale IPC socket %s: %w", path, err)
	}
	return nil
}

// startIPC serves the RPC API plus admin_* on a unix socket that only the
// node's user can open.
func (n *Node) startIPC(mode string) error {
	path := n.cfg.IPCPath
	if len(path) > 100 { // sun_path limit (104 on macOS, 108 on Linux)
		return fmt.Errorf("IPC path too long (%d bytes): %s", len(path), path)
	}
	if err := clearStaleSocket(path); err != nil {
		return err
	}
	a := &rpcapi.AdminBackend{DataDir: n.cfg.DataDir, Mode: mode, P2P: n.P2P}
	if k := n.cfg.ValidatorKey; k != nil {
		addr := k.Address()
		a.Validator = &addr
	}
	srv, err := rpcapi.NewIPCServer(&rpcapi.Backend{Chain: n.Chain, Pool: n.Pool, Engine: engineStatus{n}}, a)
	if err != nil {
		return err
	}
	srv.SetBatchLimits(DefaultRPCBatchLimit, RPCBatchResponseLimit)
	old := syscall.Umask(0o077)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	os.Chmod(path, 0o600)
	n.ipc, n.ipcLn = srv, ln
	go srv.ServeListener(ln)
	n.cfg.Logger.Info("IPC endpoint opened", "path", path)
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
	}
	if n.engineRunning { // Start may have failed before launching the engine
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
	if n.ipcLn != nil {
		n.ipcLn.Close()
		n.ipc.Stop()
		os.Remove(n.cfg.IPCPath)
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
