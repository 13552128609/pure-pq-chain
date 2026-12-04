// Command pqbench measures transaction throughput of a running PQ-Chain.
//
// It funds N fresh sender accounts from a funded keystore, pre-signs M
// transfers per sender in parallel (SLH-DSA signing is slow, so it is kept
// out of the measured window), submits everything at once, and reports how
// many transactions each block carried and the sustained TPS.
package main

import (
	"context"
	"flag"
	"fmt"
	"math/big"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/wanchain/pure-pq-chain/client"
	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

func main() {
	url := flag.String("rpc", "http://127.0.0.1:8545", "node RPC URL")
	keyFile := flag.String("key", "", "funded keystore")
	pwFile := flag.String("password-file", "", "password file")
	senders := flag.Int("senders", 16, "number of sender accounts")
	perSender := flag.Int("txs", 60, "transactions per sender (<= 64, the pool's per-account limit)")
	algName := flag.String("alg", pq.Default.String(), "sender signature algorithm")
	flag.Parse()
	if err := run(*url, *keyFile, *pwFile, *senders, *perSender, *algName); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(url, keyFile, pwFile string, nSenders, perSender int, algName string) error {
	alg, err := pq.AlgByName(algName)
	if err != nil {
		return err
	}
	pwb, err := os.ReadFile(pwFile)
	if err != nil {
		return err
	}
	master, err := pq.LoadKeyFile(keyFile, strings.TrimSpace(string(pwb)))
	if err != nil {
		return err
	}
	c, err := client.Dial(url)
	if err != nil {
		return err
	}
	ctx := context.Background()
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return err
	}
	gp, err := c.GasPrice(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("pqbench: %d senders x %d txs, %s, %d CPUs\n", nSenders, perSender, alg, runtime.NumCPU())

	// 1. Generate senders and fund them (one tx per sender from master).
	t0 := time.Now()
	keys := make([]*pq.PrivateKey, nSenders)
	parallel(nSenders, func(i int) {
		keys[i], _ = pq.GenerateKey(alg)
	})
	fund := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	nonce, err := c.PendingNonce(ctx, master.Address())
	if err != nil {
		return err
	}
	fundTxs := make([]*types.Transaction, nSenders)
	parallel(nSenders, func(i int) {
		to := keys[i].Address()
		fundTxs[i], _ = types.SignTx(types.NewTx(types.TxData{ChainID: chainID, Nonce: nonce + uint64(i), GasPrice: gp,
			Gas: core.IntrinsicGas(nil), To: &to, Value: fund}), master)
	})
	for _, tx := range fundTxs {
		if _, err := c.SendTransaction(ctx, tx); err != nil {
			return fmt.Errorf("funding: %w", err)
		}
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	if _, err := c.WaitReceipt(wctx, fundTxs[len(fundTxs)-1].Hash()); err != nil {
		cancel()
		return fmt.Errorf("funding not mined: %w", err)
	}
	cancel()
	fmt.Printf("funded %d senders in %s\n", nSenders, time.Since(t0).Round(time.Millisecond))

	// 2. Pre-sign all load transactions in parallel (not part of the TPS window).
	t0 = time.Now()
	total := nSenders * perSender
	txs := make([]*types.Transaction, total)
	sink := common.HexToAddress("0x000000000000000000000000000000000000beef")
	parallel(total, func(j int) {
		s, n := j/perSender, j%perSender
		txs[j], _ = types.SignTx(types.NewTx(types.TxData{ChainID: chainID, Nonce: uint64(n), GasPrice: gp,
			Gas: core.IntrinsicGas(nil), To: &sink, Value: big.NewInt(1)}), keys[s])
	})
	signDur := time.Since(t0)
	fmt.Printf("pre-signed %d txs in %s (%.1f signatures/s on %d CPUs, %d bytes each)\n",
		total, signDur.Round(time.Millisecond), float64(total)/signDur.Seconds(), runtime.NumCPU(), txs[0].Size())

	// 3. Submit everything, then watch blocks.
	startHead, _ := c.BlockNumber(ctx)
	t0 = time.Now()
	var sendErr int
	var mu sync.Mutex
	parallel(total, func(j int) {
		if _, err := c.SendTransaction(ctx, txs[j]); err != nil {
			mu.Lock()
			sendErr++
			if sendErr <= 3 {
				fmt.Println("send error:", err)
			}
			mu.Unlock()
		}
	})
	fmt.Printf("submitted %d txs in %s (%d rejected)\n", total, time.Since(t0).Round(time.Millisecond), sendErr)

	type blk struct {
		n, txs  uint64
		size    uint64
		gasUsed uint64
		time    uint64
	}
	var blocks []blk
	included := uint64(0)
	deadline := time.Now().Add(5 * time.Minute)
	next := startHead + 1
	for included < uint64(total-sendErr) && time.Now().Before(deadline) {
		head, _ := c.BlockNumber(ctx)
		for ; next <= head; next++ {
			var b map[string]interface{}
			if err := c.Call(ctx, &b, "eth_getBlockByNumber", hexutil.EncodeUint64(next), false); err != nil || b == nil {
				break
			}
			n := uint64(len(b["transactions"].([]interface{})))
			x := blk{n: next, txs: n, size: hexU(b["size"]), gasUsed: hexU(b["gasUsed"]), time: hexU(b["timestamp"])}
			blocks = append(blocks, x)
			included += n
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Report: blocks that carried load.
	var loaded []blk
	for _, b := range blocks {
		if b.txs > 0 {
			loaded = append(loaded, b)
		}
	}
	fmt.Printf("\n%-8s %-6s %-10s %-10s %s\n", "block", "txs", "size(KB)", "gas", "timestamp")
	for _, b := range blocks {
		fmt.Printf("%-8d %-6d %-10.1f %-10d %d\n", b.n, b.txs, float64(b.size)/1024, b.gasUsed, b.time)
	}
	if len(loaded) == 0 {
		return fmt.Errorf("no load transactions were included")
	}
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].n < loaded[j].n })
	first, last := loaded[0], loaded[len(loaded)-1]
	var maxTx uint64
	for _, b := range loaded {
		if b.txs > maxTx {
			maxTx = b.txs
		}
	}
	// TPS over the block-time window: from the block before the first loaded one.
	period := uint64(5)
	if len(blocks) >= 2 {
		period = blocks[1].time - blocks[0].time
	}
	span := float64(last.time-first.time) + float64(period)
	fmt.Printf("\nincluded %d/%d txs in %d blocks (#%d..#%d); max %d txs/block\n",
		included, total, len(loaded), first.n, last.n, maxTx)
	fmt.Printf("sustained throughput: %.1f TPS over %.0f s of block time\n", float64(included)/span, span)
	return nil
}

func hexU(v interface{}) uint64 {
	s, _ := v.(string)
	n, _ := hexutil.DecodeUint64(s)
	return n
}

func parallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.NumCPU())
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			f(i)
		}(i)
	}
	wg.Wait()
}
