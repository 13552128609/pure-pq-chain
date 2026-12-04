package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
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
	prefNum     = []byte("pq/n/") // num -> hash
	prefBlock   = []byte("pq/b/") // hash -> block rlp
	prefReceipt = []byte("pq/r/") // hash -> receipts rlp
	prefTxLoc   = []byte("pq/t/") // txhash -> (blockhash, index)
)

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

	mu   sync.RWMutex
	head *types.Block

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
	}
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
		if err := bc.writeBlock(gb, nil); err != nil {
			return nil, err
		}
		if err := db.Put(keyGenesis, gjson); err != nil {
			return nil, err
		}
		bc.head = gb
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
	bc.head = head
	return bc, nil
}

func (bc *BlockChain) Config() *Config   { return bc.cfg }
func (bc *BlockChain) Genesis() *Genesis { return bc.genesis }

// Close flushes and closes the database.
func (bc *BlockChain) Close() error {
	bc.tdb.Close()
	return bc.db.Close()
}

// CurrentBlock returns the head block.
func (bc *BlockChain) CurrentBlock() *types.Block {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.head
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
	for i, r := range rs {
		tx := b.Transactions()[i]
		r.BlockHash, r.BlockNumber, r.TxIndex = blockHash, b.Number(), uint(i)
		r.From, r.To, r.GasPrice = tx.From(), tx.To(), tx.GasPrice().Uint64()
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

// VerifyHeader checks a header against its parent and the validator set.
func (bc *BlockChain) VerifyHeader(b *types.Block, parent *types.Block) error {
	h := b.Header()
	if h.ParentHash != parent.Hash() || h.Number != parent.Number()+1 {
		return fmt.Errorf("block %d does not extend head %d", h.Number, parent.Number())
	}
	if h.Time < parent.Time()+bc.cfg.BlockPeriod {
		return fmt.Errorf("block time %d too early (parent %d, period %d)", h.Time, parent.Time(), bc.cfg.BlockPeriod)
	}
	if h.Time > uint64(time.Now().Unix())+MaxFutureDrift {
		return fmt.Errorf("block time %d too far in the future", h.Time)
	}
	if want := bc.cfg.ProposerFor(h.Number); h.Proposer != want {
		return fmt.Errorf("wrong proposer %s, expected %s", h.Proposer, want)
	}
	if h.GasLimit != parent.Header().GasLimit {
		return errors.New("gas limit change not allowed")
	}
	if h.GasUsed > h.GasLimit {
		return errors.New("gas used exceeds gas limit")
	}
	if len(h.Extra) > 32 {
		return errors.New("extra data too long")
	}
	if b.Size() > MaxBlockSize {
		return errors.New("block too large")
	}
	if types.DeriveRoot(b.Transactions()) != h.TxRoot {
		return errors.New("tx root mismatch")
	}
	// Seal key must be the registered key for the proposer.
	s := b.Seal()
	reg := bc.cfg.ValKeys[h.Proposer]
	if uint8(reg.Alg) != s.Alg || string(reg.Bytes) != string(s.PubKey) {
		return errors.New("seal key is not the registered validator key")
	}
	return b.VerifySeal()
}

// InsertBlock validates and executes b on top of the current head and makes
// it the new head.
func (bc *BlockChain) InsertBlock(b *types.Block) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()

	parent := bc.head
	if b.Number() <= parent.Number() {
		if known := bc.GetBlockByNumber(b.Number()); known != nil && known.Hash() == b.Hash() {
			return ErrKnownBlock
		}
	}
	if err := bc.VerifyHeader(b, parent); err != nil {
		return err
	}
	sdb, err := bc.StateAt(parent.StateRoot())
	if err != nil {
		return err
	}
	receipts, gasUsed, err := ProcessBlock(bc.cfg, sdb, b)
	if err != nil {
		return err
	}
	h := b.Header()
	if gasUsed != h.GasUsed {
		return fmt.Errorf("gas used mismatch: header %d, computed %d", h.GasUsed, gasUsed)
	}
	if r := types.DeriveRoot(receipts); r != h.ReceiptRoot {
		return fmt.Errorf("receipt root mismatch")
	}
	root, err := sdb.Commit(Rules, h.Number)
	if err != nil {
		return err
	}
	if root != h.StateRoot {
		return fmt.Errorf("state root mismatch: header %s, computed %s", h.StateRoot, root)
	}
	if err := bc.tdb.Commit(root, false); err != nil {
		return err
	}
	if err := bc.writeBlock(b, receipts); err != nil {
		return err
	}
	bc.head = b
	bc.notify(b)
	return nil
}

func (bc *BlockChain) writeBlock(b *types.Block, receipts types.Receipts) error {
	batch := bc.db.NewBatch()
	enc, err := rlp.EncodeToBytes(b)
	if err != nil {
		return err
	}
	h := b.Hash()
	batch.Put(hashKey(prefBlock, h), enc)
	batch.Put(numKey(b.Number()), h[:])
	rs := receipts
	if rs == nil {
		rs = types.Receipts{}
	}
	renc, err := rlp.EncodeToBytes(rs)
	if err != nil {
		return err
	}
	batch.Put(hashKey(prefReceipt, h), renc)
	for i, tx := range b.Transactions() {
		loc, _ := rlp.EncodeToBytes(&txLoc{Block: h, Index: uint64(i)})
		batch.Put(hashKey(prefTxLoc, tx.Hash()), loc)
	}
	batch.Put(keyHead, h[:])
	return batch.Write()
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
