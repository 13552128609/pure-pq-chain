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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
)

// Limits. Variables so tests can shrink them.
var (
	MaxPerAccount       = 64
	MaxTotal            = 8192
	MaxNonceGap         = 64
	MaxBytes            = 64 << 20 // all pooled txs (a tx may be up to 256 KB: count alone allowed 2 GB)
	MaxAccountBytes     = 4 << 20
	MaxQueuedPerAccount = 16            // txs that cannot run yet (a nonce gap before them)
	QueuedLifetime      = 3 * time.Hour // queued txs older than this are dropped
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
	added    map[common.Hash]time.Time // admission time (queued-tx lifetime)
	bytes    int                       // encoded size of all pooled txs
	accBytes map[common.Address]int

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
		added:    map[common.Hash]time.Time{},
		accBytes: map[common.Address]int{},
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
	if tx.Nonce() > stateNonce+uint64(MaxNonceGap) {
		return ErrNonceGap
	}
	balance := st.GetBalance(from).ToBig()

	// Cheap admission checks first, so a rejected tx costs no signature check.
	p.mu.Lock()
	_, err = p.admitLocked(tx, from, stateNonce, balance)
	p.mu.Unlock()
	if err != nil {
		return err
	}

	// Expensive part, outside the lock.
	if _, err := tx.Verify(p.cfg.ChainID); err != nil {
		return err
	}

	// The pool may have changed while we verified: decide again, under the
	// same lock as the insertion.
	p.mu.Lock()
	defer p.mu.Unlock()
	evict, err := p.admitLocked(tx, from, stateNonce, balance)
	if err != nil {
		return err
	}
	for _, v := range evict {
		p.removeLocked(v)
	}
	if old := p.accounts[from][tx.Nonce()]; old != nil {
		p.removeLocked(old)
	}
	acc := p.accounts[from]
	if acc == nil {
		acc = map[uint64]*types.Transaction{}
		p.accounts[from] = acc
	}
	acc[tx.Nonce()] = tx
	p.all[tx.Hash()] = tx
	p.added[tx.Hash()] = time.Now()
	sz := int(tx.Size())
	p.bytes += sz
	p.accBytes[from] += sz
	go p.notify(tx)
	return nil
}

// admitLocked decides whether tx may enter the pool now. It returns the
// transactions to evict to make room (cheaper ones from other accounts), or
// an error. It changes nothing.
func (p *Pool) admitLocked(tx *types.Transaction, from common.Address, stateNonce uint64, balance *big.Int) ([]*types.Transaction, error) {
	if _, ok := p.all[tx.Hash()]; ok {
		return nil, ErrKnown
	}
	acc := p.accounts[from]
	old := acc[tx.Nonce()]
	oldSize := 0
	if old != nil {
		// Replacement requires a >=10% higher gas price.
		min := new(big.Int).Div(new(big.Int).Mul(old.GasPrice(), big.NewInt(110)), big.NewInt(100))
		if tx.GasPrice().Cmp(min) < 0 {
			return nil, ErrUnderpriced
		}
		oldSize = int(old.Size())
	}
	size := int(tx.Size())

	// The account must be able to pay for everything it has pooled, not just
	// for each tx on its own (otherwise one funded key fills the pool).
	total := new(big.Int).Set(tx.Cost())
	for _, t := range acc {
		if t != old {
			total.Add(total, t.Cost())
		}
	}
	if total.Cmp(balance) > 0 {
		return nil, core.ErrInsufficientFunds
	}

	if old == nil {
		if len(acc) >= MaxPerAccount {
			return nil, ErrAccountCap
		}
		// Txs that cannot run yet (a nonce gap before them) are limited
		// separately: they never leave the pool by being mined.
		end := stateNonce // first nonce not covered by a gap-free run
		for acc[end] != nil {
			end++
		}
		if tx.Nonce() > end {
			queued := 0
			for n := range acc {
				if n > end {
					queued++
				}
			}
			if queued >= MaxQueuedPerAccount {
				return nil, ErrAccountCap
			}
		}
	}
	if p.accBytes[from]-oldSize+size > MaxAccountBytes {
		return nil, ErrAccountCap
	}

	// Pool-wide caps: make room by evicting the cheapest transactions of
	// other accounts (always an account's highest nonce, so no gap is
	// created), but only ones paying less than tx.
	count, bytes := len(p.all), p.bytes-oldSize+size
	if old == nil {
		count++
	}
	var evict []*types.Transaction
	taken := map[common.Address]int{} // evicted per account (from its top nonce down)
	for count > MaxTotal || bytes > MaxBytes {
		v := p.cheapestTailLocked(from, taken)
		if v == nil || v.GasPrice().Cmp(tx.GasPrice()) >= 0 {
			return nil, ErrPoolFull
		}
		evict = append(evict, v)
		taken[v.From()]++
		count--
		bytes -= int(v.Size())
	}
	return evict, nil
}

// cheapestTailLocked returns the lowest-priced "tail" transaction (highest
// remaining nonce of its account, skipping `taken` already chosen ones) of
// any account other than except.
func (p *Pool) cheapestTailLocked(except common.Address, taken map[common.Address]int) *types.Transaction {
	var best *types.Transaction
	for addr, acc := range p.accounts {
		if addr == except || taken[addr] >= len(acc) {
			continue
		}
		nonces := make([]uint64, 0, len(acc))
		for n := range acc {
			nonces = append(nonces, n)
		}
		sort.Slice(nonces, func(i, j int) bool { return nonces[i] > nonces[j] })
		t := acc[nonces[taken[addr]]]
		if best == nil || t.GasPrice().Cmp(best.GasPrice()) < 0 {
			best = t
		}
	}
	return best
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
	delete(p.added, tx.Hash())
	from := tx.From()
	sz := int(tx.Size())
	p.bytes -= sz
	if p.accBytes[from] -= sz; p.accBytes[from] <= 0 {
		delete(p.accBytes, from)
	}
	if acc := p.accounts[from]; acc != nil {
		if acc[tx.Nonce()] == tx {
			delete(acc, tx.Nonce())
		}
		if len(acc) == 0 {
			delete(p.accounts, from)
		}
	}
}

// Reset drops transactions made stale by the new head state, and queued
// transactions (still behind a nonce gap) older than QueuedLifetime.
func (p *Pool) Reset() {
	st, err := p.chain.State()
	if err != nil {
		return
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var drop []*types.Transaction
	for addr, acc := range p.accounts {
		n := st.GetNonce(addr)
		end := n
		for acc[end] != nil {
			end++
		}
		for nonce, tx := range acc {
			if nonce < n || (nonce > end && now.Sub(p.added[tx.Hash()]) > QueuedLifetime) {
				drop = append(drop, tx)
			}
		}
	}
	for _, tx := range drop {
		p.removeLocked(tx)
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
