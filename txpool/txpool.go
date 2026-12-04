// Package txpool holds pending transactions until they are included.
//
// Admission order is chosen so the expensive SLH-DSA verification (~1-4ms)
// runs only after all cheap checks (size, chain id, gas, nonce, balance).
package txpool

import (
	"container/heap"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
)

const (
	MaxPerAccount = 64
	MaxTotal      = 8192
	MaxNonceGap   = 64
)

var (
	ErrKnown       = errors.New("already known")
	ErrPoolFull    = errors.New("txpool is full")
	ErrAccountCap  = errors.New("too many pending txs for account")
	ErrNonceGap    = errors.New("nonce too far in the future")
	ErrUnderpriced = errors.New("replacement transaction underpriced")
)

// Pool is a simple nonce-ordered, price-prioritised transaction pool.
type Pool struct {
	chain *core.BlockChain
	cfg   *core.Config

	mu       sync.Mutex
	all      map[common.Hash]*types.Transaction
	accounts map[common.Address]map[uint64]*types.Transaction

	subMu sync.Mutex
	subs  []chan *types.Transaction
}

// SubscribeNewTxs returns a channel receiving every newly admitted tx.
func (p *Pool) SubscribeNewTxs() <-chan *types.Transaction {
	ch := make(chan *types.Transaction, 1024)
	p.subMu.Lock()
	p.subs = append(p.subs, ch)
	p.subMu.Unlock()
	return ch
}

func (p *Pool) notify(tx *types.Transaction) {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	for _, ch := range p.subs {
		select {
		case ch <- tx:
		default: // slow subscriber drops gossip; peers re-learn via block inclusion
		}
	}
}

// New creates a pool and starts following chain head events.
func New(chain *core.BlockChain) *Pool {
	p := &Pool{
		chain:    chain,
		cfg:      chain.Config(),
		all:      map[common.Hash]*types.Transaction{},
		accounts: map[common.Address]map[uint64]*types.Transaction{},
	}
	ch := chain.SubscribeChainHead()
	go func() {
		for range ch {
			p.Reset()
		}
	}()
	return p
}

// Add validates and inserts tx.
func (p *Pool) Add(tx *types.Transaction) error {
	if err := core.ValidateTxStateless(p.cfg, tx); err != nil {
		return err
	}
	from := tx.From() // claimed; authenticated below
	st, err := p.chain.State()
	if err != nil {
		return err
	}
	stateNonce := st.GetNonce(from)
	if tx.Nonce() < stateNonce {
		return core.ErrNonceTooLow
	}
	if tx.Nonce() > stateNonce+MaxNonceGap {
		return ErrNonceGap
	}
	cost, overflow := uint256.FromBig(tx.Cost())
	if overflow || st.GetBalance(from).Cmp(cost) < 0 {
		return core.ErrInsufficientFunds
	}

	p.mu.Lock()
	if _, ok := p.all[tx.Hash()]; ok {
		p.mu.Unlock()
		return ErrKnown
	}
	if old := p.accounts[from][tx.Nonce()]; old != nil {
		// Replacement requires a >=10% higher gas price.
		min := new(big.Int).Div(new(big.Int).Mul(old.GasPrice(), big.NewInt(110)), big.NewInt(100))
		if tx.GasPrice().Cmp(min) < 0 {
			p.mu.Unlock()
			return ErrUnderpriced
		}
	} else {
		if len(p.all) >= MaxTotal {
			p.mu.Unlock()
			return ErrPoolFull
		}
		if len(p.accounts[from]) >= MaxPerAccount {
			p.mu.Unlock()
			return ErrAccountCap
		}
	}
	p.mu.Unlock()

	// Expensive part, outside the lock.
	if _, err := tx.Verify(p.cfg.ChainID); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.all[tx.Hash()]; ok {
		return ErrKnown
	}
	acc := p.accounts[from]
	if acc == nil {
		acc = map[uint64]*types.Transaction{}
		p.accounts[from] = acc
	}
	if old := acc[tx.Nonce()]; old != nil {
		delete(p.all, old.Hash())
	}
	acc[tx.Nonce()] = tx
	p.all[tx.Hash()] = tx
	go p.notify(tx)
	return nil
}

// Get returns a pooled transaction.
func (p *Pool) Get(h common.Hash) *types.Transaction {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.all[h]
}

// Count returns the number of pooled transactions.
func (p *Pool) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.all)
}

// PendingNonce returns the next nonce for addr, counting pooled txs.
func (p *Pool) PendingNonce(addr common.Address) (uint64, error) {
	st, err := p.chain.State()
	if err != nil {
		return 0, err
	}
	n := st.GetNonce(addr)
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.accounts[addr][n] != nil {
		n++
	}
	return n, nil
}

// Pending returns executable transactions: per account a gap-free nonce
// run starting at the state nonce, merged across accounts by gas price.
func (p *Pool) Pending() []*types.Transaction {
	st, err := p.chain.State()
	if err != nil {
		return nil
	}
	p.mu.Lock()
	var runs [][]*types.Transaction
	for addr, acc := range p.accounts {
		var run []*types.Transaction
		for n := st.GetNonce(addr); acc[n] != nil; n++ {
			run = append(run, acc[n])
		}
		if len(run) > 0 {
			runs = append(runs, run)
		}
	}
	p.mu.Unlock()

	// Deterministic tie-break so tests are stable.
	sort.Slice(runs, func(i, j int) bool { return runs[i][0].Hash().Cmp(runs[j][0].Hash()) < 0 })
	h := &priceHeap{}
	for _, r := range runs {
		heap.Push(h, r)
	}
	var out []*types.Transaction
	for h.Len() > 0 {
		r := heap.Pop(h).([]*types.Transaction)
		out = append(out, r[0])
		if len(r) > 1 {
			heap.Push(h, r[1:])
		}
	}
	return out
}

// Remove evicts transactions (e.g. ones the block builder found invalid).
func (p *Pool) Remove(txs ...*types.Transaction) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tx := range txs {
		p.removeLocked(tx)
	}
}

func (p *Pool) removeLocked(tx *types.Transaction) {
	if _, ok := p.all[tx.Hash()]; !ok {
		return
	}
	delete(p.all, tx.Hash())
	from := tx.From()
	if acc := p.accounts[from]; acc != nil {
		if acc[tx.Nonce()] == tx {
			delete(acc, tx.Nonce())
		}
		if len(acc) == 0 {
			delete(p.accounts, from)
		}
	}
}

// Reset drops transactions made stale by the new head state.
func (p *Pool) Reset() {
	st, err := p.chain.State()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, acc := range p.accounts {
		n := st.GetNonce(addr)
		for nonce, tx := range acc {
			if nonce < n {
				delete(acc, nonce)
				delete(p.all, tx.Hash())
			}
		}
		if len(acc) == 0 {
			delete(p.accounts, addr)
		}
	}
}

func (p *Pool) String() string { return fmt.Sprintf("txpool(%d)", p.Count()) }

type priceHeap [][]*types.Transaction

func (h priceHeap) Len() int            { return len(h) }
func (h priceHeap) Less(i, j int) bool  { return h[i][0].GasPrice().Cmp(h[j][0].GasPrice()) > 0 }
func (h priceHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *priceHeap) Push(x interface{}) { *h = append(*h, x.([]*types.Transaction)) }
func (h *priceHeap) Pop() interface{} {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
