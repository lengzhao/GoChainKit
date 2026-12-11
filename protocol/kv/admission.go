package kv

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/core"
)

// CheckAdmission classifies a KV transaction against head state using the
// same nonce rule as execution: consumed nonces are rejected, the next nonce is
// executable, and later nonces are deferred with their predecessor gap.
func CheckAdmission(ctx context.Context, chainID string, state core.StateReader, t core.Transaction) (core.Admission, error) {
	if err := ctx.Err(); err != nil {
		return core.Admission{}, err
	}
	v, err := UnwrapTransaction(t)
	if err == nil {
		err = v.Verify(chainID)
	}
	if err != nil {
		return core.Admission{}, fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	sender := v.Sender()
	stored, err := state.Get(ctx, []byte(nonceKey(sender)))
	var previous uint64
	switch {
	case errors.Is(err, core.ErrNotFound):
	case err != nil:
		return core.Admission{}, err
	case len(stored) != 8:
		return core.Admission{}, fmt.Errorf("invalid stored nonce")
	default:
		previous = binary.BigEndian.Uint64(stored)
	}
	if previous == ^uint64(0) || v.Nonce <= previous {
		return core.Admission{}, &core.TransactionError{TransactionID: t.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("nonce already consumed")}
	}
	gap := v.Nonce - previous - 1
	return core.Admission{Deferred: gap != 0, Sender: string(sender[:]), Gap: gap}, nil
}

func (p *protocol) CheckAdmission(ctx context.Context, _ core.ChainStore, _ core.Block, state core.StateReader, t core.Transaction) (core.Admission, error) {
	return CheckAdmission(ctx, p.network, state, t)
}

var _ core.AdmissionChecker = (*protocol)(nil)
