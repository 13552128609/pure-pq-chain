package txpool

import (
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// withLimits shrinks the pool limits for one test.
func withLimits(t *testing.T, total, perAcct, queued int, bytes int) {
	old := []int{MaxTotal, MaxPerAccount, MaxQueuedPerAccount, MaxBytes}
	MaxTotal, MaxPerAccount, MaxQueuedPerAccount, MaxBytes = total, perAcct, queued, bytes
	t.Cleanup(func() { MaxTotal, MaxPerAccount, MaxQueuedPerAccount, MaxBytes = old[0], old[1], old[2], old[3] })
}

func keys(t *testing.T, n int, first byte) []*pq.PrivateKey {
	var out []*pq.PrivateKey
	for i := 0; i < n; i++ {
		out = append(out, key(t, first+byte(i)))
	}
	return out
}

// Concurrent adds cannot overshoot MaxTotal: the capacity check is repeated
// under the lock that inserts.
func TestConcurrentAddsRespectCap(t *testing.T) {
	withLimits(t, 8, 64, 16, 64<<20)
	ks := keys(t, 16, 20)
	_, p, _ := setup(t, ks...)
	txs := make([]*types.Transaction, len(ks))
	for i, k := range ks {
		txs[i] = tx(t, k, 0, gwei)
	}
	var wg sync.WaitGroup
	for _, x := range txs {
		wg.Add(1)
		go func(x *types.Transaction) { defer wg.Done(); p.Add(x) }(x)
	}
	wg.Wait()
	if n := p.Count(); n > MaxTotal {
		t.Fatalf("pool holds %d txs, cap %d", n, MaxTotal)
	}
}

// Two txs for the same nonce added concurrently: the higher price always
// wins (the replacement price rule is re-checked after verification).
func TestConcurrentReplacementKeepsHigherPrice(t *testing.T) {
	a := key(t, 40)
	for i := 0; i < 4; i++ {
		_, p, _ := setup(t, a)
		hi, lo := tx(t, a, 0, big.NewInt(100e9)), tx(t, a, 0, big.NewInt(50e9))
		var wg sync.WaitGroup
		for _, x := range []*types.Transaction{lo, hi} {
			wg.Add(1)
			go func(x *types.Transaction) { defer wg.Done(); p.Add(x) }(x)
		}
		wg.Wait()
		pend := p.Pending()
		if len(pend) != 1 || pend[0].GasPrice().Cmp(big.NewInt(100e9)) != 0 {
			t.Fatalf("run %d: pending %d txs, want the 100 gwei one", i, len(pend))
		}
	}
}

// Txs behind a nonce gap are capped per account and expire.
func TestQueuedLimitAndLifetime(t *testing.T) {
	withLimits(t, 8192, 64, 3, 64<<20)
	a := key(t, 41)
	_, p, _ := setup(t, a)
	for n := uint64(2); n < 5; n++ { // nonces 0,1 missing: all queued
		if err := p.Add(tx(t, a, n, gwei)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Add(tx(t, a, 5, gwei)); !errors.Is(err, ErrAccountCap) {
		t.Fatalf("4th queued tx: %v, want account cap", err)
	}
	// Executable txs are not limited by the queued cap.
	if err := p.Add(tx(t, a, 0, gwei)); err != nil {
		t.Fatalf("executable tx: %v", err)
	}
	old := QueuedLifetime
	QueuedLifetime = 0
	defer func() { QueuedLifetime = old }()
	time.Sleep(time.Millisecond)
	p.Reset()
	if n := p.Count(); n != 1 {
		t.Fatalf("after expiry %d txs, want only the executable one", n)
	}
}

// An account must afford everything it has pooled, not each tx on its own.
func TestCumulativeBalance(t *testing.T) {
	a := key(t, 42)
	_, p, _ := setup(t, a) // funded with 1e18 wei
	price := big.NewInt(2e13) // cost per tx = 24000 gas * 2e13 + 1 = 4.8e17 + 1
	for n := uint64(0); n < 2; n++ {
		if err := p.Add(tx(t, a, n, price)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Add(tx(t, a, 2, price)); !errors.Is(err, core.ErrInsufficientFunds) {
		t.Fatalf("third tx: %v, want insufficient funds", err)
	}
}

// When full, a better-paying tx evicts the cheapest one of another account;
// a tx that pays no more than the cheapest is refused.
func TestEvictionByPrice(t *testing.T) {
	withLimits(t, 2, 64, 16, 64<<20)
	ks := keys(t, 3, 50)
	_, p, _ := setup(t, ks...)
	cheap := tx(t, ks[0], 0, gwei)
	for _, x := range []*types.Transaction{cheap, tx(t, ks[1], 0, big.NewInt(3e9))} {
		if err := p.Add(x); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Add(tx(t, ks[2], 0, gwei)); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("equal price into a full pool: %v, want full", err)
	}
	rich := tx(t, ks[2], 0, big.NewInt(5e9))
	if err := p.Add(rich); err != nil {
		t.Fatalf("better-paying tx: %v", err)
	}
	if p.Count() != 2 || p.Get(cheap.Hash()) != nil || p.Get(rich.Hash()) == nil {
		t.Fatal("cheapest tx not evicted")
	}
}

// The byte cap holds even when the count cap does not bind.
func TestByteCap(t *testing.T) {
	a, b := key(t, 60), key(t, 61)
	one := tx(t, a, 0, gwei)
	withLimits(t, 8192, 64, 16, int(one.Size())+100)
	_, p, _ := setup(t, a, b)
	if err := p.Add(one); err != nil {
		t.Fatal(err)
	}
	if err := p.Add(tx(t, b, 0, gwei)); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("over the byte cap: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bytes != int(one.Size()) {
		t.Fatalf("byte accounting %d, want %d", p.bytes, one.Size())
	}
}
