package evm_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	geth "github.com/ethereum/go-ethereum/core"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
)

// TestAdmissionRejectsBelowIntrinsicGas checks that admission applies the same
// intrinsic gas rule as execution: one gas short is permanently invalid at
// admission and rejected by execution; exactly enough is admitted and executes.
func TestAdmissionRejectsBelowIntrinsicGas(t *testing.T) {
	e, genesis, _ := setup(t)
	ctx := context.Background()
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	data := []byte{1, 0, 2, 0, 3} // 3 non-zero (16 each), 2 zero (4 each)
	const intrinsic = 21000 + 3*16 + 2*4
	short := signed(t, e, 0, &to, data, intrinsic-1, 0)
	_, err := e.CheckAdmission(ctx, modeltest.Reader(genesis), short, nil)
	if !errors.Is(err, core.ErrInvalidTransaction) || !errors.Is(err, geth.ErrIntrinsicGas) {
		t.Fatal("gas below intrinsic must be permanently invalid at admission", err)
	}
	if _, err = e.ExecuteInContext(ctx, modeltest.Reader(genesis), []core.Transaction{short}, execution{1}); !errors.Is(err, core.ErrInvalidTransaction) || !errors.Is(err, geth.ErrIntrinsicGas) {
		t.Fatal("execution disagrees with admission on intrinsic gas", err)
	}
	exact := signed(t, e, 0, &to, data, intrinsic, 0)
	if a, err := e.CheckAdmission(ctx, modeltest.Reader(genesis), exact, nil); err != nil || a.Deferred {
		t.Fatal("exact intrinsic gas refused", a, err)
	}
	if _, err = e.ExecuteInContext(ctx, modeltest.Reader(genesis), []core.Transaction{exact}, execution{1}); err != nil {
		t.Fatal("exact intrinsic gas failed execution", err)
	}
	// Contract creation costs 53000 before data under Homestead rules.
	create := signed(t, e, 0, nil, []byte{0}, 53000+3, 0)
	if _, err = e.CheckAdmission(ctx, modeltest.Reader(genesis), create, nil); !errors.Is(err, geth.ErrIntrinsicGas) {
		t.Fatal("creation below intrinsic gas admitted", err)
	}
	if _, err = e.ExecuteInContext(ctx, modeltest.Reader(genesis), []core.Transaction{create}, execution{1}); !errors.Is(err, geth.ErrIntrinsicGas) {
		t.Fatal("execution disagrees on creation intrinsic gas", err)
	}
}
