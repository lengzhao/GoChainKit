package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	"github.com/lengzhao/GoChainKit/model/system"
)

// One batch owns all mutable execution state for a single block. The engine
// can execute other blocks concurrently with independent gas and quota limits.
type blockBatch struct {
	sourceHeight  uint64
	published     sourceUsage
	engine        *Engine
	st            store
	env           model.ExecutionContext
	rule          FeeRule
	prices        feeState
	used          uint64
	cross         *blockCross
	gas           uint64
	flow          system.Flow
	fees, created assetcap.Amount
	receipts      []core.Receipt
	// Reuse only the synchronous root frame. Handlers never retain it.
	root      execution.Context
	last      Receipt
	lastBytes []byte
}

// ExecuteInContext runs a batch in order. Batches without contract
// transactions use a plain read-through view; a batch with one runs on a
// journal so each contract transaction can be rolled back on its own.
func (e *Engine) ExecuteInContext(ctx context.Context, parent core.StateReader, txs []core.Transaction, env model.ExecutionContext) (model.Transition, error) {
	var (
		st      store
		journal capstate.Journal
		v       *view.View
	)
	b, err := e.block(env)
	if err != nil {
		return model.Transition{}, err
	}
	if e.contracts != nil && (hasContract(txs) || hasCall(b)) {
		if journal, err = e.contracts.journals.New(ctx, stateReader{parent}); err != nil {
			return model.Transition{}, err
		}
		st = journal
	} else {
		v = view.New(parent)
		st = viewStore{v}
	}

	batch := blockBatch{engine: e, st: st, env: env, receipts: make([]core.Receipt, 0, len(txs))}
	batch.rule, batch.prices, err = e.nextRule(ctx, parent, env)
	if err != nil {
		return model.Transition{}, err
	}
	if err := batch.begin(ctx, b, journal); err != nil {
		return model.Transition{}, err
	}
	for _, tx := range txs {
		if err := batch.execute(ctx, tx); err != nil {
			return model.Transition{}, err
		}
	}
	return batch.finish(ctx, journal, v)
}

func (batch *blockBatch) begin(ctx context.Context, b *shardcap.Block, journal capstate.Journal) error {
	e := batch.engine
	if height, ok := batch.env.(model.HeightContext); ok && e.contracts != nil {
		if err := expireObjects(ctx, batch.st, height.Height()); err != nil {
			return err
		}
	}
	if e.contracts != nil && e.contracts.source != nil {
		if err := batch.settleSources(ctx); err != nil {
			return err
		}
	}
	if b != nil {
		b.Output = new(shardcap.OutputBuilder)
		batch.cross = &blockCross{e: e, b: b, quota: b.Layout.Quota(), gas: map[uint64]uint64{}, limit: e.crossGas()}
		if err := e.native.BeginBlock(ctx, batch.st, b); err != nil {
			return err
		}
	}
	var err error
	batch.flow.In, err = e.consume(ctx, batch.st, journal, batch.env, batch.cross)
	if err != nil {
		return err
	}
	return nil
}

func (batch *blockBatch) execute(ctx context.Context, tx core.Transaction) error {
	if err := batch.engine.ValidateTransaction(ctx, tx); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Builders drop rejected transactions; importers reject the block.
		return &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	prepared := tx.(*transaction)
	t := prepared.value
	price := batch.engine.gasPrice(batch.rule)
	reserve, err := gasFee(t.GasLimit, price)
	reject := func(d core.TransactionDisposition, msg string) error {
		return &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf("%s", msg)}
	}
	if err != nil || t.MaxFee.Less(reserve) {
		if batch.engine.pricing != nil && err == nil {
			return reject(core.TransactionDeferred, "fee below current base price")
		}
		return reject(core.TransactionRejected, "insufficient MaxFee")
	}
	if batch.engine.pricing != nil && uint64(len(batch.receipts)) >= batch.engine.priceParams.MaxTransactions {
		return reject(core.TransactionDeferred, "block transaction limit reached")
	}
	if t.GasLimit > batch.engine.schedule().BlockGas-batch.gas {
		return reject(core.TransactionDeferred, "block gas limit reached")
	}
	bal, nonce, err := read(ctx, batch.st, prepared.sender)
	if err != nil {
		return err
	}
	if t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	left, err := bal.Sub(reserve)
	if err != nil || left.Less(prepared.cost) {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	// A fixed, direct debit can share the nonce/reservation write. Never
	// pre-debit an allowance. A direct method cannot revert after consuming
	// the prepaid amount (a failed credit rejects the entire transition).
	var prepaid assetcap.Amount
	if !prepared.cost.IsZero() && prepared.native.Gas() <= t.GasLimit {
		prepaid = prepared.cost
		left, err = left.Sub(prepaid)
		if err != nil {
			return err
		}
	}
	var result execution.Result
	if t.IsPublish() {
		result.Receipt, err = batch.publish(ctx, prepared)
		if err != nil {
			return err
		}
	}
	batch.gas += t.GasLimit
	if err = batch.st.Set(ctx, key(prepared.sender), encodeAccount(left, t.Nonce)); err != nil {
		return err
	}
	if !t.IsPublish() {
		result, err = batch.call(ctx, prepared, prepaid)
	}
	if err != nil {
		return err
	}
	if !prepaid.IsZero() && result.Receipt.Status != "" && result.Receipt.Status != StatusSuccess {
		return fmt.Errorf("direct debit not settled")
	}
	if result.Receipt.GasUsed > t.GasLimit {
		return fmt.Errorf("gas exceeds limit")
	}
	batch.used += result.Receipt.GasUsed
	result.Fee, err = gasFee(result.Receipt.GasUsed, price)
	if err != nil {
		return err
	}
	result.Receipt.Refund, err = reserve.Sub(result.Fee)
	if err != nil {
		return err
	}
	if !result.Receipt.Refund.IsZero() {
		if err = system.CreditBalance(ctx, batch.st, prepared.sender, result.Receipt.Refund); err != nil {
			return err
		}
	}
	return batch.record(tx.ID(), result)
}

func (batch *blockBatch) call(ctx context.Context, tx *transaction, prepaid assetcap.Amount) (execution.Result, error) {
	t := tx.value
	c := &batch.root
	*c = execution.Context{Prepaid: prepaid, Metadata: t.metadata(), Tx: tx, Store: batch.st, GasLimit: t.Gas(), Contract: t.Contract, Method: t.Method, Env: batch.env}
	if bc := batch.cross; bc != nil {
		c.Block = bc.b
		c.Outbound = &execution.Sender{Block: bc.b, Tx: tx, Quota: bc.quota, UsedGas: bc.gas, Limit: bc.limit}
	}
	result, err := batch.engine.invoke(ctx, c, t.Args, tx.native, batch.cross)
	if err != nil {
		if errors.Is(err, system.ErrFunds) {
			return execution.Result{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
		return execution.Result{}, err
	}
	if err := publishMessages(c.Outbound, &result.Receipt); err != nil {
		return execution.Result{}, err
	}
	if batch.flow.Out, err = batch.flow.Out.Add(result.Out); err == nil {
		batch.created, err = batch.created.Add(result.Burn)
	}
	if err != nil {
		return execution.Result{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	return result, nil
}

func (batch *blockBatch) record(id core.ID, result execution.Result) error {
	fees, err := batch.fees.Add(result.Fee)
	if err != nil {
		return &core.TransactionError{TransactionID: id, Disposition: core.TransactionRejected, Cause: fmt.Errorf("fee total overflow")}
	}
	receipt := result.Receipt
	if receipt.Status == "" {
		receipt.Status = StatusSuccess
	}
	receipt.Fee = result.Fee
	// Identical empty results are common in transfer batches. Cache the
	// encoding locally and still give each receipt independently owned bytes.
	var data []byte
	simple := receipt.Output == nil && receipt.Messages == nil && receipt.Events == nil
	prev := batch.last
	if simple && batch.lastBytes != nil && receipt.Status == prev.Status && receipt.GasUsed == prev.GasUsed && receipt.Fee == prev.Fee && receipt.Refund == prev.Refund && receipt.Contract == prev.Contract {
		data = bytes.Clone(batch.lastBytes)
	} else {
		data, err = wirecodec.Marshal(receipt)
		if err != nil {
			return err
		}
		if simple {
			batch.last = receipt
			batch.lastBytes = data
		}
	}
	batch.fees = fees
	batch.receipts = append(batch.receipts, core.Receipt{TransactionID: id, Data: data})
	return nil
}

func (batch *blockBatch) finish(ctx context.Context, journal capstate.Journal, v *view.View) (model.Transition, error) {
	if batch.engine.shard != nil {
		if err := system.SettleTreasury(ctx, batch.st, batch.flow, batch.fees, batch.created); err != nil {
			return model.Transition{}, err
		}
	}
	if batch.engine.pricing != nil {
		if err := batch.settlePricing(ctx); err != nil {
			return model.Transition{}, err
		}
	}
	// Keep transaction positions stable. OutboundEnvelopes restores execution order.
	if batch.cross != nil {
		batch.receipts = append(batch.receipts, batch.cross.derived...)
	}
	out := model.Transition{Receipts: batch.receipts}
	if journal != nil {
		changes, err := journal.Changes(ctx)
		if err != nil {
			return model.Transition{}, err
		}
		out.Writes, out.Deletes = changes.Writes, changes.Deletes
	} else {
		out.Writes, out.Deletes = v.Changes()
	}
	if out.Writes == nil {
		out.Writes = map[string][]byte{}
	}
	out.Effects = []model.Effect{asset.Fee(batch.fees)}
	return out, nil
}
