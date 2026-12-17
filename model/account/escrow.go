package account

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

func escrowKey(id core.ID) string     { return "model/account/escrow/" + string(id) }
func escrowUsedKey(id core.ID) string { return "model/account/escrow-used/" + string(id) }
func (e *Engine) Lock(ctx context.Context, parent core.StateReader, lock assetcap.Lock) (model.Transition, error) {
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	if lock.ID == "" || lock.Amount.IsZero() {
		return model.Transition{}, fmt.Errorf("invalid escrow")
	}
	state := view.New(parent)
	k := escrowKey(lock.ID)
	if exists, err := state.Has(ctx, k); err != nil {
		return model.Transition{}, err
	} else if exists {
		return model.Transition{}, fmt.Errorf("escrow exists")
	}
	if used, err := state.Has(ctx, escrowUsedKey(lock.ID)); err != nil {
		return model.Transition{}, err
	} else if used {
		return model.Transition{}, fmt.Errorf("escrow ID consumed")
	}
	balance, nonce, err := read(ctx, state, lock.Owner)
	if err != nil {
		return model.Transition{}, err
	}
	left, err := balance.Sub(lock.Amount)
	if err != nil {
		return model.Transition{}, fmt.Errorf("insufficient escrow funds")
	}
	// Owner ‖ 16-byte amount.
	record := lock.Amount.Append(append([]byte(nil), lock.Owner[:]...))
	return model.Transition{Writes: map[string][]byte{key(lock.Owner): encodeAccount(left, nonce), k: record}}, nil
}
func (e *Engine) Release(ctx context.Context, parent core.StateReader, release assetcap.Release) (model.Transition, error) {
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	if release.ID == "" {
		return model.Transition{}, fmt.Errorf("escrow ID required")
	}
	state := view.New(parent)
	k := escrowKey(release.ID)
	record, exists, err := state.Get(ctx, k)
	if err != nil {
		return model.Transition{}, err
	}
	if !exists {
		return model.Transition{}, core.ErrNotFound
	}
	if len(record) != 32+assetcap.AmountSize {
		return model.Transition{}, fmt.Errorf("corrupt escrow")
	}
	amount, _ := assetcap.AmountFromBytes(record[32:])
	if amount.IsZero() {
		return model.Transition{}, fmt.Errorf("corrupt empty escrow")
	}
	balance, nonce, err := read(ctx, state, release.To)
	if err != nil {
		return model.Transition{}, err
	}
	balance, err = balance.Add(amount)
	if err != nil {
		return model.Transition{}, err
	}
	return model.Transition{Writes: map[string][]byte{key(release.To): encodeAccount(balance, nonce), escrowUsedKey(release.ID): []byte{1}}, Deletes: []string{k}}, nil
}

var _ assetcap.Escrow = (*Engine)(nil)
