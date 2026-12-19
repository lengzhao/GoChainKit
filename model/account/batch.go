package account

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// One batch owns all mutable execution state for a single block. The engine
// can execute other blocks concurrently with independent gas and quota limits.
type blockBatch struct {
	engine        *Engine
	st            store
	env           model.ExecutionContext
	rule          FeeRule
	cross         *blockCross
	gas           uint64
	flow          system.Flow
	fees, created assetcap.Amount
	receipts      []core.Receipt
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

	batch := blockBatch{engine: e, st: st, env: env}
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
	batch.rule, err = e.feesAt(batch.env)
	return err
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
	var result execution.Result
	var err error
	switch t := prepared.value; t.Kind {
	case KindTransfer:
		result.Fee, err = batch.engine.transfer(ctx, batch.st, tx, t, batch.rule)
	case KindDeploy, KindCall:
		result, err = batch.call(ctx, prepared)
	default:
		return fmt.Errorf("unsupported operation %d", t.Kind)
	}
	if err != nil {
		return err
	}
	return batch.record(tx.ID(), result)
}

func (batch *blockBatch) call(ctx context.Context, tx *transaction) (execution.Result, error) {
	t := tx.value
	c := &execution.Context{Metadata: t.metadata(), Tx: tx, Store: batch.st, GasLimit: t.Gas(), Deploy: t.Kind == KindDeploy, Rule: batch.rule, Env: batch.env}
	if bc := batch.cross; bc != nil {
		c.Block = bc.b
		c.Outbound = &execution.Sender{Block: bc.b, Tx: tx, Quota: bc.quota, UsedGas: bc.gas, Limit: bc.limit}
	}
	var handler execution.Contract = &vmExecution{engine: batch.engine, gas: &batch.gas, cross: batch.cross}
	var input []byte
	if c.Deploy {
		input = t.Payload.(*DeployPayload).Code
	} else {
		p := t.Payload.(*CallPayload)
		c.Contract, input = p.Contract, p.Input
		if tx.native != nil {
			handler = batch.engine.native.Prepared(*tx.native)
		}
	}
	result, err := handler.Call(ctx, c, input)
	if err != nil {
		return execution.Result{}, err
	}
	if sends := c.Outbound; sends != nil && len(sends.Messages) > 0 {
		if err := sends.Commit(); err != nil {
			return execution.Result{}, err
		}
		for _, m := range sends.Messages {
			raw, err := c.Block.Output.Append(c.Block.Layout, c.Block.Slot, m)
			if err != nil {
				return execution.Result{}, err
			}
			result.Receipt.Messages = append(result.Receipt.Messages, raw)
		}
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
	fees, err := asset.Add(batch.fees, result.Fee)
	if err != nil {
		return &core.TransactionError{TransactionID: id, Disposition: core.TransactionRejected, Cause: fmt.Errorf("fee total overflow")}
	}
	receipt := result.Receipt
	if receipt.Status == "" {
		receipt.Status = StatusSuccess
	}
	receipt.Fee = result.Fee
	data, err := wirecodec.Marshal(receipt)
	if err != nil {
		return err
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
