package utxo

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

func escrowKey(id core.ID) string     { return "model/utxo/escrow/" + string(id) }
func escrowUsedKey(id core.ID) string { return "model/utxo/escrow-used/" + string(id) }
func systemOutpoint(domain string, id core.ID) Outpoint {
	hash := sha256.Sum256(append([]byte(domain), []byte(id)...))
	return Outpoint{TransactionID: hash}
}
func (e *Engine) Lock(ctx context.Context, parent core.StateReader, lock assetcap.Lock) (model.Transition, error) {
	if e.maturity != 0 {
		return model.Transition{}, fmt.Errorf("context-free escrow unavailable with coinbase maturity")
	}
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	amount, err := asset.Uint64(lock.Amount)
	if err != nil {
		return model.Transition{}, err
	}
	if lock.ID == "" || amount == 0 {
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
	// Outputs are keyed by outpoint, not owner, so selection scans the output
	// prefix in ascending key order and stops once the amount is covered.
	out := model.Transition{Writes: map[string][]byte{}}
	var selected uint64
	errEnough := errors.New("escrow selection complete")
	err = state.Scan(ctx, outputPrefix, func(key string, value []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		coin, err := decode(value)
		if err != nil {
			return err
		}
		if coin.To != lock.Owner {
			return nil
		}
		selected, err = asset.AddUint64(selected, coin.Amount)
		if err != nil {
			return err
		}
		out.Deletes = append(out.Deletes, key, ownerKey(coin.To, key))
		if selected >= amount {
			return errEnough
		}
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return model.Transition{}, err
	}
	if selected < amount {
		return model.Transition{}, fmt.Errorf("insufficient escrow funds")
	}
	if selected > amount {
		changeKey := outputKey(systemOutpoint("gochainkit/utxo/escrow-change/v1\x00", lock.ID))
		if exists, err := state.Has(ctx, changeKey); err != nil {
			return model.Transition{}, err
		} else if exists {
			return model.Transition{}, fmt.Errorf("escrow change collision")
		}
		out.Writes[changeKey] = encode(Output{To: lock.Owner, Amount: selected - amount})
		out.Writes[ownerKey(lock.Owner, changeKey)] = []byte{1}
	}
	out.Writes[k] = binary.BigEndian.AppendUint64(append([]byte(nil), lock.Owner[:]...), amount)
	return out, nil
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
	if len(record) != 40 {
		return model.Transition{}, fmt.Errorf("corrupt escrow")
	}
	amount := binary.BigEndian.Uint64(record[32:])
	if amount == 0 {
		return model.Transition{}, fmt.Errorf("corrupt empty escrow")
	}
	releasedKey := outputKey(systemOutpoint("gochainkit/utxo/escrow-release/v1\x00", release.ID))
	if exists, err := state.Has(ctx, releasedKey); err != nil {
		return model.Transition{}, err
	} else if exists {
		return model.Transition{}, fmt.Errorf("escrow release collision")
	}
	return model.Transition{Writes: map[string][]byte{releasedKey: encode(Output{To: release.To, Amount: amount}), ownerKey(release.To, releasedKey): []byte{1}, escrowUsedKey(release.ID): []byte{1}}, Deletes: []string{k}}, nil
}

var _ assetcap.Escrow = (*Engine)(nil)
