// Package miner runs the block production loop for a validator.
//
// M1: round-robin proposer from the genesis validator set, one block every
// BlockPeriod seconds. M3 replaces this with the BFT engine.
package miner

import (
	"context"
	"log/slog"
	"time"

	"github.com/wanchain/pure-pq-chain/core"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
	"github.com/wanchain/pure-pq-chain/txpool"
)

// Producer builds and inserts blocks when this node is the proposer.
type Producer struct {
	chain *core.BlockChain
	pool  *txpool.Pool
	key   *pq.PrivateKey
	log   *slog.Logger
	now   func() time.Time
}

func New(chain *core.BlockChain, pool *txpool.Pool, key *pq.PrivateKey, log *slog.Logger) *Producer {
	return &Producer{chain: chain, pool: pool, key: key, log: log, now: time.Now}
}

// Run produces blocks until ctx is cancelled.
func (p *Producer) Run(ctx context.Context) {
	period := p.chain.Config().BlockPeriod
	for {
		parent := p.chain.CurrentBlock()
		next := parent.Number() + 1
		slot := parent.Time() + period
		if nowSec := uint64(p.now().Unix()); nowSec > slot {
			slot = nowSec
		}
		wait := time.Until(time.Unix(int64(slot), 0))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if p.chain.CurrentBlock().Hash() != parent.Hash() {
			continue // head moved (e.g. imported), re-plan
		}
		if p.chain.Config().ProposerFor(next) != p.key.Address() {
			// Not our turn; wait a period for someone else's block.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(period) * time.Second):
			}
			continue
		}
		start := time.Now()
		res, err := p.chain.BuildBlock(parent, slot, p.pool.Pending(), p.key)
		if err != nil {
			p.log.Error("build block failed", "number", next, "err", err)
			time.Sleep(time.Second)
			continue
		}
		for tx, reason := range res.Dropped {
			p.log.Debug("dropping invalid tx", "hash", tx.Hash(), "err", reason)
			p.pool.Remove(tx)
		}
		if err := p.chain.InsertBlock(res.Block); err != nil {
			p.log.Error("insert own block failed", "number", next, "err", err)
			time.Sleep(time.Second)
			continue
		}
		b := res.Block
		p.log.Info("produced block", "number", b.Number(), "hash", b.Hash().TerminalString(),
			"txs", len(b.Transactions()), "gas", b.Header().GasUsed, "size", b.Size(),
			"elapsed", time.Since(start).Round(time.Millisecond))
	}
}
