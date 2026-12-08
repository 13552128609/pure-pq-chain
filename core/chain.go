package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// MaxFutureDrift is how far ahead of local time a block timestamp may be.
const MaxFutureDrift = 15 // seconds

// Database key layout (all under a "pq/" prefix so it cannot collide with
// the trie nodes go-ethereum writes into the same key-value store).
var (
	keyHead     = []byte("pq/head")
	keyGenesis  = []byte("pq/genesis")
	keyPruned   = []byte("pq/pruned") // highest block number whose history was deleted (absent = none)
	prefNum     = []byte("pq/n/")     // num -> hash
	prefBlock   = []byte("pq/b/")     // hash -> block rlp
	prefReceipt = []byte("pq/r/")     // hash -> receipts rlp
	prefTxLoc   = []byte("pq/t/")     // txhash -> (blockhash, index)
	prefCert    = []byte("pq/c/")     // num -> commit certificate rlp
	prefValset  = []byte("pq/v/")     // epoch -> validator set rlp
	prefPending = []byte("pq/p/")     // epoch -> pending validator changes rlp
)

func u64Key(p []byte, n uint64) []byte {
	return binary.BigEndian.AppendUint64(append([]byte{}, p...), n)
}

func numKey(n uint64) []byte {
	k := append([]byte{}, prefNum...)
	return binary.BigEndian.AppendUint64(k, n)
}
func hashKey(p []byte, h common.Hash) []byte { return append(append([]byte{}, p...), h[:]...) }

type txLoc struct {
	Block common.Hash
	Index uint64
}

// ErrKnownBlock is returned when inserting a block that is already in the chain.
var ErrKnownBlock = errors.New("block already known")

// ChainHeadEvent is sent to subscribers after a new head is written.
type ChainHeadEvent struct{ Block *types.Block }

// BlockChain stores blocks and state and validates new blocks.
type BlockChain struct {
	cfg     *Config
	genesis *Genesis
	db      ethdb.Database
	tdb     *triedb.Database
	sdb     state.Database

	mu      sync.RWMutex
	head    *types.Block                // guarded by mu
	headPtr atomic.Pointer[types.Block] // same block, for lock-free readers
	closed  bool                        // guarded by mu
	// life is held for reading by work that uses the databases outside mu
	// (block execution in prepare, block building, eth_call); Close takes it
	// for writing, so it waits for that work instead of closing under it.
	// Lock order: life before mu.
	life sync.RWMutex

	prepMu    sync.Mutex
	prepared  map[common.Hash]*prepared // validated proposals' executions, by block hash
	prepOrder []common.Hash
	evmConfig *params.ChainConfig
	retention uint64 // 0 = archive; otherwise keep bodies of the newest N blocks
	// pruned is the highest block whose body/receipts/certificate were
	// deleted (0 = none); blocks 1..pruned are gone. Persisted in keyPruned,
	// so it stays true when the retention setting changes between restarts.
	pruned  atomic.Uint64
	vsMu    sync.Mutex
	valsets map[uint64]*ValidatorSet // epoch -> set (cache of prefValset), guarded by vsMu
	pending []types.ValidatorChange  // accepted changes in the head's epoch

	subMu sync.Mutex
	subs  []chan ChainHeadEvent
}

// OpenDatabase opens a Pebble database at path, or an in-memory one if path is "".
func OpenDatabase(path string) (ethdb.Database, error) {
	if path == "" {
		return rawdb.NewMemoryDatabase(), nil
	}
	kv, err := pebble.New(path, 64, 64, "pqchain/", false)
	if err != nil {
		return nil, err
	}
	return rawdb.NewDatabase(kv), nil
}

// NewBlockChain opens the chain in db, writing genesis if db is empty. If db
// already holds a chain, its genesis must match g.
func NewBlockChain(db ethdb.Database, g *Genesis) (*BlockChain, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	tdb := triedb.NewDatabase(db, triedb.HashDefaults)
	bc := &BlockChain{
		cfg:     g.Config(),
		genesis: g,
		db:      db,
		tdb:     tdb,
		sdb:     state.NewDatabase(tdb, state.NewCodeDB(db)),
		valsets: map[uint64]*ValidatorSet{},
	}
	bc.evmConfig = EVMChainConfig(bc.cfg.ChainID)
	gjson, _ := json.Marshal(g)

	headHash, _ := db.Get(keyHead)
	if len(headHash) == 0 {
		sdb, err := state.New(types.EmptyRoot, bc.sdb)
		if err != nil {
			return nil, err
		}
		gb, err := g.ToBlock(sdb)
		if err != nil {
			return nil, err
		}
		if err := tdb.Commit(gb.StateRoot(), false); err != nil {
			return nil, err
		}
		vs, err := g.ValidatorSet()
		if err != nil {
			return nil, err
		}
		batch := db.NewBatch()
		bc.putValset(batch, 0, vs)
		if err := bc.writeBlock(batch, gb, nil, nil); err != nil {
			return nil, err
		}
		if err := db.Put(keyGenesis, gjson); err != nil {
			return nil, err
		}
		bc.setHead(gb)
		return bc, nil
	}
	stored, _ := db.Get(keyGenesis)
	if string(stored) != string(gjson) {
		return nil, errors.New("database was initialised with a different genesis")
	}
	head := bc.GetBlockByHash(common.BytesToHash(headHash))
	if head == nil {
		return nil, errors.New("head block missing from database")
	}
	bc.setHead(head)
	if err := bc.loadPending(); err != nil {
		return nil, err
	}
	bc.loadPruned()
	return bc, nil
}

// loadPruned restores how much history was deleted. Databases written before
// the marker existed are probed: deleted history is always a prefix 1..k.
func (bc *BlockChain) loadPruned() {
	if v, err := bc.db.Get(keyPruned); err == nil && len(v) == 8 {
		bc.pruned.Store(binary.BigEndian.Uint64(v))
		return
	}
	head := bc.head.Number()
	if head == 0 || bc.GetBlockByNumber(1) != nil {
		return
	}
	lo, hi := uint64(1), head // block lo is missing, block hi is stored (the head)
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if bc.GetBlockByNumber(mid) == nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	bc.pruned.Store(lo)
}

func (bc *BlockChain) Config() *Config   { return bc.cfg }
func (bc *BlockChain) Genesis() *Genesis { return bc.genesis }

// ErrChainClosed is returned by writes after Close.
var ErrChainClosed = errors.New("blockchain is closed")

// Close waits for any insertion in progress, then flushes and closes the
// database. Later insertions fail with ErrChainClosed instead of writing to
// a closed store.
func (bc *BlockChain) Close() error {
	bc.life.Lock() // waits for blocks being executed outside bc.mu
	defer bc.life.Unlock()
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.closed {
		return nil
	}
	bc.closed = true
	bc.tdb.Close()
	return bc.db.Close()
}

// CurrentBlock returns the head block. It takes no lock, so RPC reads and
// the consensus engine are never stalled behind a long insertion.
func (bc *BlockChain) CurrentBlock() *types.Block { return bc.headPtr.Load() }

// setHead records b as the head; callers hold bc.mu (or are the constructor).
func (bc *BlockChain) setHead(b *types.Block) {
	bc.head = b
	bc.headPtr.Store(b)
}

// StateAt opens the state for the given root.
func (bc *BlockChain) StateAt(root common.Hash) (*state.StateDB, error) {
	return state.New(root, bc.sdb)
}

// State opens the head state.
func (bc *BlockChain) State() (*state.StateDB, error) {
	return bc.StateAt(bc.CurrentBlock().StateRoot())
}

func (bc *BlockChain) GetBlockByHash(h common.Hash) *types.Block {
	data, err := bc.db.Get(hashKey(prefBlock, h))
	if err != nil || len(data) == 0 {
		return nil
	}
	b := new(types.Block)
	if err := rlp.DecodeBytes(data, b); err != nil {
		return nil
	}
	return b
}

func (bc *BlockChain) GetBlockByNumber(n uint64) *types.Block {
	h, err := bc.db.Get(numKey(n))
	if err != nil || len(h) == 0 {
		return nil
	}
	return bc.GetBlockByHash(common.BytesToHash(h))
}

// GetReceipts returns the receipts of a block with lookup fields filled in.
func (bc *BlockChain) GetReceipts(blockHash common.Hash) types.Receipts {
	data, err := bc.db.Get(hashKey(prefReceipt, blockHash))
	if err != nil || len(data) == 0 {
		return nil
	}
	var rs types.Receipts
	if err := rlp.DecodeBytes(data, &rs); err != nil {
		return nil
	}
	b := bc.GetBlockByHash(blockHash)
	if b == nil {
		return nil
	}
	logIndex := uint(0)
	for i, r := range rs {
		tx := b.Transactions()[i]
		r.BlockHash, r.BlockNumber, r.TxIndex = blockHash, b.Number(), uint(i)
		r.From, r.To, r.GasPrice = tx.From(), tx.To(), tx.GasPrice().Uint64()
		if tx.To() == nil {
			r.ContractAddress = crypto.CreateAddress(r.From, tx.Nonce())
		}
		for _, l := range r.Logs {
			l.BlockNumber, l.BlockHash, l.BlockTimestamp = b.Number(), blockHash, b.Time()
			l.TxHash, l.TxIndex, l.Index = tx.Hash(), uint(i), logIndex
			logIndex++
		}
	}
	return rs
}

// GetTransaction looks up a mined transaction.
func (bc *BlockChain) GetTransaction(h common.Hash) (*types.Transaction, *types.Block, uint64) {
	data, err := bc.db.Get(hashKey(prefTxLoc, h))
	if err != nil || len(data) == 0 {
		return nil, nil, 0
	}
	var loc txLoc
	if rlp.DecodeBytes(data, &loc) != nil {
		return nil, nil, 0
	}
	b := bc.GetBlockByHash(loc.Block)
	if b == nil || loc.Index >= uint64(len(b.Transactions())) {
		return nil, nil, 0
	}
	return b.Transactions()[loc.Index], b, loc.Index
}

// GetReceipt returns the receipt for a mined transaction.
func (bc *BlockChain) GetReceipt(h common.Hash) *types.Receipt {
	_, b, idx := bc.GetTransaction(h)
	if b == nil {
		return nil
	}
	rs := bc.GetReceipts(b.Hash())
	if idx >= uint64(len(rs)) {
		return nil
	}
	return rs[idx]
}

// SubscribeChainHead returns a channel receiving every new head.
func (bc *BlockChain) SubscribeChainHead() <-chan ChainHeadEvent {
	ch := make(chan ChainHeadEvent, 16)
	bc.subMu.Lock()
	bc.subs = append(bc.subs, ch)
	bc.subMu.Unlock()
	return ch
}

func (bc *BlockChain) notify(b *types.Block) {
	bc.subMu.Lock()
	defer bc.subMu.Unlock()
	for _, ch := range bc.subs {
		select {
		case ch <- ChainHeadEvent{Block: b}:
		default: // slow subscriber: drop, it will resync from CurrentBlock
		}
	}
}
