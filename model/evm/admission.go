package evm

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	geth "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	model "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

// CheckAdmission reads only the sender account at head, mirroring geth's
// pre-execution checks: a gas limit below the intrinsic gas, a consumed nonce
// or a contract sender is rejected; a
// later nonce is deferred with its gap; the next nonce is deferred until the
// balance covers gas×feeCap+value. It does not run the EVM.
func (e *Engine) CheckAdmission(ctx context.Context, s core.StateReader, tx core.Transaction, _ model.ExecutionContext) (core.Admission, error) {
	if err := e.ValidateTransaction(ctx, tx); err != nil {
		return core.Admission{}, err
	}
	native, err := e.native(tx)
	if err != nil {
		return core.Admission{}, fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	from, err := types.Sender(e.signer, native)
	if err != nil {
		return core.Admission{}, fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	reject := func(cause error) (core.Admission, error) {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: cause}
	}
	if err = e.checkIntrinsicGas(native, from); err != nil {
		return reject(err)
	}
	m, err := e.restore(ctx, s)
	if err != nil {
		return core.Admission{}, err
	}
	defer m.close()
	nonce, balance, code := m.state.GetNonce(from), m.state.GetBalance(from).ToBig(), m.state.GetCodeSize(from)
	if err = m.stateError(); err != nil {
		return core.Admission{}, err
	}
	if code != 0 {
		return reject(geth.ErrSenderNoEOA)
	}
	if native.Nonce() < nonce {
		return reject(geth.ErrNonceTooLow)
	}
	out := core.Admission{Sender: string(from.Bytes()), Gap: native.Nonce() - nonce}
	cost := new(big.Int).Mul(new(big.Int).SetUint64(native.Gas()), native.GasFeeCap())
	cost.Add(cost, native.Value())
	out.Deferred = out.Gap != 0 || balance.Cmp(cost) < 0
	return out, ctx.Err()
}

// checkIntrinsicGas applies the intrinsic gas rule exactly as execution does:
// geth's IntrinsicGas over the same message fields under the chain rules. Every
// fork of this London configuration activates at block zero and none by time,
// so the rules do not depend on the height or timestamp of the next block.
func (e *Engine) checkIntrinsicGas(native *types.Transaction, from common.Address) error {
	value, overflow := uint256.FromBig(native.Value())
	if overflow {
		return fmt.Errorf("evm: value overflows 256 bits")
	}
	rules := e.chain.Rules(new(big.Int), false, 0)
	gas, err := geth.IntrinsicGas(native.Data(), native.AccessList(), native.SetCodeAuthorizations(), from, native.To(), value, rules)
	if err != nil {
		return err
	}
	if native.Gas() < gas {
		return fmt.Errorf("%w: have %d, want %d", geth.ErrIntrinsicGas, native.Gas(), gas)
	}
	return nil
}

var _ model.Admitter = (*Engine)(nil)
