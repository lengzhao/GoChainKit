package account

import (
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

var errReadOnly = errors.New("write in read-only contract call")

// Wrap the journal itself so a nested frame cannot opt back into a writable host.
type readOnly struct{ state.Journal }

func (readOnly) Set(context.Context, string, []byte) error { return errReadOnly }
func (readOnly) Delete(context.Context, string) error      { return errReadOnly }

// QueryCall evaluates a call against a snapshot without a signer or a fee.
func (e *Engine) QueryCall(ctx context.Context, s core.StateReader, env model.ExecutionContext, call Call) (Receipt, error) {
	bad := Receipt{Status: StatusRevert}
	if call.GasLimit == 0 || call.GasLimit > e.schedule().MaxGas || !capcontract.ValidMethod(call.Method) || len(call.Args) > MaxInputBytes || call.Contract == (asset.Address{}) {
		return bad, fmt.Errorf("%w: invalid query", core.ErrInvalidTransaction)
	}
	method, ok := e.directory.resolve(call.Contract, call.Method)
	if !ok || method.policy.Has(system.SignedOnly|system.NestedOnly) {
		return bad, nil
	}
	if method.entry == nil {
		t, err := system.Decode(execution.Metadata{}, call)
		if err != nil || !t.Readable() {
			return bad, nil
		}
		c := &execution.Context{Contract: call.Contract, Method: call.Method, GasLimit: call.GasLimit, Env: env, Store: snapshotStore{stateReader{s}}}
		result, err := e.invoke(ctx, c, call.Args, &t, nil)
		if err != nil {
			return Receipt{}, err
		}
		r := result.Receipt
		if r.Status == "" {
			r.Status = StatusSuccess
		}
		return r, nil
	}
	if e.contracts == nil || e.contracts.runtime == nil && !system.Reserved(call.Contract) {
		return bad, nil
	}
	j, err := e.contracts.journals.New(ctx, stateReader{s})
	if err != nil {
		return bad, err
	}
	ro := readOnly{j}
	c := &execution.Context{Store: ro, Env: env, Contract: call.Contract, Method: call.Method, GasLimit: call.GasLimit}
	b, err := e.block(env)
	if err != nil {
		return bad, err
	}
	var bc *blockCross
	if b != nil {
		bc = &blockCross{e: e, b: b}
		c.Block = b
	} else if e.shard != nil {
		return bad, fmt.Errorf("missing shard query context")
	}
	result, err := e.invoke(ctx, c, call.Args, nil, bc)
	if errors.Is(err, errReadOnly) {
		return bad, nil
	}
	return result.Receipt, err
}

type snapshotStore struct{ stateReader }

func (snapshotStore) Set(context.Context, string, []byte) error { return errReadOnly }
func (snapshotStore) Delete(context.Context, string) error      { return errReadOnly }
