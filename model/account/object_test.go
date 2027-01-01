package account

import (
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	cc "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

func TestObjectExpiryBeforeSweep(t *testing.T) {
	ctx := t.Context()
	factory, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	j, err := factory.New(ctx, stateReader{core.NewMapState(nil, "")})
	if err != nil {
		t.Fatal(err)
	}
	a := asset.Address{1}
	gas := DefaultGasSchedule
	gas.ObjectBlockSeconds = 2
	call := &execution.Context{Env: blockEnv{height: 100}}
	h := host{state: j, invocation: call, contracts: &contracts{gas: gas}, stack: []asset.Address{a}}
	q := cc.ObjectRequest{Contract: ContractID(a), Sender: SenderID(asset.Address{2}), ID: "x"}
	apply := func(op string) cc.ObjectResult {
		t.Helper()
		q.Op = op
		r, e := h.ApplyObject(ctx, q)
		if e != nil {
			t.Fatal(op, e)
		}
		return r
	}
	if got := apply("create").Rent; got != 91250 {
		t.Fatal(got)
	}
	q.Key = "k"
	q.Value = []byte("abc")
	if got := apply("set").Rent; got != gas.rent(68, 365*43200) {
		t.Fatal(got)
	}
	q.Value = []byte("a")
	if got := apply("set").Rent; got != 0 {
		t.Fatal(got)
	}
	expiry := uint64(100 + 365*43200)
	call.Env = blockEnv{height: expiry}
	q.Value = nil
	if apply("exists").Exists {
		t.Fatal("expired object visible")
	}
	for _, op := range []string{"get", "set", "delete", "destroy", "owner", "transfer"} {
		q.Op = op
		if _, e := h.ApplyObject(ctx, q); !errors.Is(e, cc.ErrRejected) {
			t.Fatal(op, e)
		}
	}
	q.Key = ""
	apply("create")
	q.Key = "k"
	if apply("get").Exists {
		t.Fatal("old data leaked")
	}
	if err := expireObjects(ctx, j, expiry); err != nil {
		t.Fatal(err)
	}
	if !apply("exists").Exists {
		t.Fatal("sweep deleted replacement")
	}
	if x, e := bucket(ctx, j, expiry); e != nil || len(x) != 0 {
		t.Fatal(x, e)
	}
}

func TestExpiryBudget(t *testing.T) {
	st := viewStore{view.New(core.NewMapState(nil, ""))}
	ctx := t.Context()
	for i := 0; i < maxExpiring; i++ {
		if e := schedule(ctx, st, string(rune(i)), 1, &leasedObject{}); e != nil {
			t.Fatal(e)
		}
	}
	if e := schedule(ctx, st, "overflow", 1, &leasedObject{}); !errors.Is(e, cc.ErrRejected) {
		t.Fatal(e)
	}
	if e := schedule(ctx, st, "overflow", 2, &leasedObject{}); e != nil {
		t.Fatal(e)
	}
}
