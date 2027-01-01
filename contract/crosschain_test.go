package contract_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
)

const crossSource = `package contract

import (
	"errors"
	"strconv"

	"github.com/lengzhao/GoChainKit/contract/crosschain"
	"github.com/lengzhao/vm/contractapi"
)

func Where() uint64       { return crosschain.ShardID() }
func Near(n uint64) bool  { return crosschain.IsNeighbor(n) }
func Origin() string {
	return strconv.FormatBool(crosschain.IsCrossChain()) + "/" + strconv.FormatUint(crosschain.SourceShard(), 10) + "/" + crosschain.MessageID()
}
func Ping(target uint64, n int64) error {
	contractapi.Log("before", "n", n)
	if _,err := crosschain.Send(target,"", 50000, "Pong", n); err != nil {
		return err
	}
	contractapi.Log("after", "n", n)
	return nil
}
func PingThenFail(target uint64) error {
	crosschain.Send(target,"", 50000, "Pong", int64(1))
	return errors.New("abort after send")
}
func PingCaught(target uint64) bool {
	_,err:=crosschain.Send(target,"",50000,"Pong",int64(1));return err==nil
}
func Pong(n int64) (int64, error) {
	if !crosschain.IsCrossChain() {
		return 0, errors.New("not a cross-chain call")
	}
	v, _, _ := contractapi.GetAs[int64](contractapi.OpenObject(""), "pong")
	v += n
	return v, contractapi.SetAs(contractapi.OpenObject(""), "pong", v)
}
func Nested(peer string) (string, error) { return contractapi.CallAs[string](peer, "Origin") }
`

// crossHost is a sharded host: shard 2 with neighbors 1, 4 and 5.
type crossHost struct {
	*host
	x *fakeCross
}

func (h crossHost) CrossChain() capcontract.CrossChain { return h.x }

type sent struct {
	contract core.ID
	target   uint64
	gas      uint64
	input    []byte
}

type fakeCross struct {
	source uint64
	id     [32]byte
	sends  []sent
}

func (f *fakeCross) SourceContract() core.ID { return "origin" }
func (f *fakeCross) Shard() uint64           { return 2 }
func (f *fakeCross) Neighbor(n uint64) bool {
	return n == 1 || n == 4 || n == 5
}
func (f *fakeCross) Inbound() (uint64, [32]byte, bool) { return f.source, f.id, f.source != 0 }
func (f *fakeCross) Send(c, dest core.ID, target, gas uint64, input []byte) ([32]byte, error) {
	if !f.Neighbor(target) {
		return [32]byte{}, fmt.Errorf("not a live neighbor")
	}
	f.sends = append(f.sends, sent{c, target, gas, input})
	return [32]byte{1}, nil
}

func crossCall(t *testing.T, rt *contract.Runtime, h capcontract.Host, caller, address core.ID, fn string, args ...any) capcontract.Result {
	t.Helper()
	res, err := rt.Execute(context.Background(), capcontract.Request{Caller: caller, Contract: address, Input: input(t, fn, args...), Budget: 2_000_000}, h)
	if err != nil {
		t.Fatalf("%s: %v", fn, err)
	}
	return res
}

func TestCrossChainLibrary(t *testing.T) {
	ctx := context.Background()
	rt := open(t)
	x := &fakeCross{}
	h := crossHost{newHost(t, map[string][]byte{}, 1), x}
	address, err := rt.Deploy(ctx, h.j, compile(t, crossSource))
	if err != nil {
		t.Fatal(err)
	}
	peer, err := rt.Deploy(ctx, h.j, compile(t, crossSource+"\n// peer\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[uint64](t, crossCall(t, rt, h, "alice", address, "Where")); got != 2 {
		t.Fatalf("ShardID = %d", got)
	}
	if !decode[bool](t, crossCall(t, rt, h, "alice", address, "Near", uint64(4))) || decode[bool](t, crossCall(t, rt, h, "alice", address, "Near", uint64(3))) {
		t.Fatal("IsNeighbor")
	}
	if got := decode[string](t, crossCall(t, rt, h, "alice", address, "Origin")); got != "false/0/" {
		t.Fatalf("user call origin %q", got)
	}

	// Send: the runtime names the calling contract; gas is charged at once.
	events := len(h.events)
	r := crossCall(t, rt, h, "alice", address, "Ping", uint64(4), int64(7))
	if r.Status != capcontract.Success || r.Used < contract.CrossChainSendGas+50000 {
		t.Fatalf("Ping: %+v", r)
	}
	want, _ := contract.EncodeCall("Pong", int64(7))
	if len(x.sends) != 1 || x.sends[0].contract != address || x.sends[0].target != 4 || x.sends[0].gas != 50000 || string(x.sends[0].input) != string(want) {
		t.Fatalf("sends %+v", x.sends)
	}
	// Events logged before and after the library call are both kept, in order.
	if got := h.events[events:]; len(got) != 2 || got[0].Kind != contract.EventKind+"before" || got[1].Kind != contract.EventKind+"after" {
		t.Fatalf("events %+v", got)
	}
	// A send to a non-neighbor fails the whole call, even if the contract
	// ignores the error.
	for _, fn := range []string{"Ping", "PingCaught"} {
		args := []any{uint64(3)}
		if fn == "Ping" {
			args = append(args, int64(1))
		}
		if r := crossCall(t, rt, h, "alice", address, fn, args...); r.Status != capcontract.Revert {
			t.Fatalf("%s to non-neighbor: %+v", fn, r)
		}
	}
	if r := crossCall(t, rt, h, "alice", address, "PingThenFail", uint64(4)); r.Status != capcontract.Revert {
		t.Fatalf("PingThenFail: %+v", r)
	}
	// A user cannot call the cross-chain entry point.
	if r := crossCall(t, rt, h, "alice", address, "Pong", int64(1)); r.Status != capcontract.Revert {
		t.Fatalf("local Pong: %+v", r)
	}

	// Delivered message: only the frame the message called sees it.
	x.source, x.id = 4, [32]byte{9, 9}
	caller := capcontract.CrossChainCaller(4)
	if got := decode[string](t, crossCall(t, rt, h, caller, address, "Origin")); got != "true/4/"+hex.EncodeToString(x.id[:]) {
		t.Fatalf("delivered origin %q", got)
	}
	if got := decode[int64](t, crossCall(t, rt, h, caller, address, "Pong", int64(5))); got != 5 {
		t.Fatalf("Pong = %d", got)
	}
	if got := decode[string](t, crossCall(t, rt, h, caller, address, "Nested", string(peer))); got != "false/0/" {
		t.Fatalf("nested origin %q", got)
	}
	// A user transaction in a block that also delivers messages is local.
	if got := decode[string](t, crossCall(t, rt, h, "alice", address, "Origin")); got != "false/0/" {
		t.Fatalf("user origin in delivering block %q", got)
	}
}

// Without a CrossChain context (plain chains) the library reports shard 0
// without neighbors, and Send fails.
func TestCrossChainLibraryOffShard(t *testing.T) {
	rt := open(t)
	h := newHost(t, map[string][]byte{}, 1)
	address, err := rt.Deploy(context.Background(), h.j, compile(t, crossSource))
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[uint64](t, crossCall(t, rt, h, "alice", address, "Where")); got != 0 {
		t.Fatalf("ShardID off shard = %d", got)
	}
	if decode[bool](t, crossCall(t, rt, h, "alice", address, "Near", uint64(1))) {
		t.Fatal("neighbor off shard")
	}
	if r := crossCall(t, rt, h, "alice", address, "Ping", uint64(4), int64(1)); r.Status != capcontract.Revert {
		t.Fatalf("Ping off shard: %+v", r)
	}
	_ = errors.New
}

func TestCrossSendGas(t *testing.T) {
	ctx := context.Background()
	pkg := compile(t, crossSource)
	run := func(cost, perByte, maxInput uint64, reject bool) (capcontract.RuntimeID, uint64) {
		t.Helper()
		rt, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout, CrossSendGas: cost, CrossByteGas: perByte, CrossMaxInput: maxInput})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Stop(ctx)
		x := &fakeCross{}
		h := crossHost{newHost(t, map[string][]byte{}, 1), x}
		addr, err := rt.Deploy(ctx, h.j, pkg)
		if err != nil {
			t.Fatal(err)
		}
		r := crossCall(t, rt, h, "alice", addr, "Ping", uint64(4), int64(7))
		if reject {
			if r.Status == capcontract.Success || len(x.sends) != 0 {
				t.Fatalf("oversize send: %+v", r)
			}
			return rt.Identity(), r.Used
		}
		if r.Status != capcontract.Success || len(x.sends) != 1 || x.sends[0].gas != 50000 {
			t.Fatalf("cost %d: %+v", cost, r)
		}
		return rt.Identity(), r.Used
	}
	id, used := run(0, 0, 0, false)
	if explicit, gas := run(20000, 0, 768, false); explicit != id || gas != used {
		t.Fatal("explicit default changed identity or gas")
	}
	if custom, gas := run(80000, 0, 0, false); custom == id || gas != used+60000 {
		t.Fatalf("custom identity %s, gas %d, baseline %d", custom, gas, used)
	}
	input, err := contract.EncodeCall("Pong", int64(7))
	if err != nil {
		t.Fatal(err)
	}
	size := uint64(len(input))
	priced, gas := run(0, 4, 0, false)
	if priced == id || gas != used+4*size {
		t.Fatalf("byte fee: got %d want %d", gas, used+4*size)
	}
	limited, gas := run(0, 4, size, false)
	if limited == priced || gas != used+4*size {
		t.Fatal("exact size or limit identity")
	}
	run(0, 4, size-1, true)
	for _, cfg := range []contract.Config{{CrossSendGas: contract.DefaultMaxGas}, {CrossMaxInput: 953}, {CrossByteGas: ^uint64(0)}} {
		cfg.CacheDir = t.TempDir()
		if rt, err := contract.Open(ctx, cfg); err == nil {
			rt.Stop(ctx)
			t.Fatalf("accepted invalid config %+v", cfg)
		}
	}
}
