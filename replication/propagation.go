package replication

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// receiveTransactions processes both requests and responses under mu.
// Remember validated transactions before admission so they are not echoed.
func (p *chainSync) receiveTransactions(ctx context.Context, peer string, values [][]byte) error {
	for _, v := range values {
		tx, e := p.Rules.DecodeTransaction(v)
		if e != nil {
			return e
		}
		if p.known.contains(peer, tx.ID()) {
			continue
		}
		if e = p.Rules.ValidateTransaction(ctx, tx); e != nil {
			return e
		}
		p.known.mark(peer, tx.ID())
		if e = p.admit(ctx, tx); e != nil {
			return e
		}
	}
	return nil
}

func (p *chainSync) admit(ctx context.Context, tx core.Transaction) error {
	_, e := p.Ledger.Transaction(ctx, tx.ID())
	if e == nil {
		return nil
	}
	if !onlyExpected(e, func(e error) bool { return e == core.ErrNotFound }) {
		return localService(e)
	}
	e = p.Pool.Add(ctx, tx)
	if e == nil || onlyExpected(e, func(e error) bool {
		return e == core.ErrReplacement || e == core.ErrFull || e == core.ErrInvalidTransaction
	}) {
		return nil
	}
	return localService(e)
}

// pendingBytes rotates the starting candidate so a full pool cannot starve
// later transactions. The request budget accommodates a maximal KV transaction.
// Pools exposing core.ExecutableMempool propagate only executable entries, so
// entries deferred locally are not relayed for peers to hold.
func (p *chainSync) pendingBytes(ctx context.Context, peer string, budget int) ([][]byte, error) {
	list := p.Pool.Candidates
	if executable, ok := p.Pool.(core.ExecutableMempool); ok {
		list = executable.Executable
	}
	txs, e := list(ctx)
	if e != nil {
		return nil, e
	}
	p.known.prune(peer, txs)
	if len(txs) == 0 {
		return nil, nil
	}
	start := p.gossipOffset % len(txs)
	p.gossipOffset = (start + 1) % len(txs)
	var out [][]byte
	used := 0
	for i := 0; i < len(txs); i++ {
		tx := txs[(start+i)%len(txs)]
		if p.known.contains(peer, tx.ID()) {
			continue
		}
		data, e := p.Rules.EncodeTransaction(tx)
		if e != nil {
			return nil, e
		}
		if len(data) > budget-used {
			continue
		}
		out = append(out, data)
		used += len(data)
		p.known.mark(peer, tx.ID())
	}
	return out, nil
}
