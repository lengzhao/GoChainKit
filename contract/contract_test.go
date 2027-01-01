package contract_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit/build"
)

const counterSource = `package contract

import (
	"errors"
	"github.com/lengzhao/vm/contractapi"
)

func Add(a, b int64) int64 { return a + b }
func Incr(n int64) (int64, error) {
	v, _, err := contractapi.GetAs[int64](contractapi.OpenObject(""), "count")
	if err != nil {
		return 0, err
	}
	v += n
	if err := contractapi.SetAs(contractapi.OpenObject(""), "count", v); err != nil {
		return 0, err
	}
	contractapi.Log("incr", "by", n, "sender", contractapi.Sender())
	return v, nil
}
func Count() int64 {
	v, _, _ := contractapi.GetAs[int64](contractapi.OpenObject(""), "count")
	return v
}
func Height() uint64 { return contractapi.BlockHeight() }
func Fail(n int64) error {
	contractapi.SetAs(contractapi.OpenObject(""), "count", n)
	contractapi.Log("fail")
	return errors.New("boom")
}
func Burn() int64 {
	contractapi.OpenObject("").Set("burn", []byte("x"))
	s := int64(0)
	for i := int64(0); i < 100000000; i++ {
		s += i
	}
	return s
}
func Relay(a string, n int64) (int64, error) { return contractapi.CallAs[int64](a, "Incr", n) }
`

var (
	compileMu sync.Mutex
	compiled  = map[string][]byte{}
)

// compile builds each source once per test binary; compilation is off-chain.
func compile(t *testing.T, source string) []byte {
	t.Helper()
	compileMu.Lock()
	defer compileMu.Unlock()
	if p, ok := compiled[source]; ok {
		return p
	}
	dir, err := osMkdirTemp()
	if err != nil {
		t.Fatal(err)
	}
	p, err := compiler.Compile(context.Background(), source, dir)
	if err != nil {
		t.Fatal(err)
	}
	compiled[source] = p
	return p
}

func counterPackage(t *testing.T) []byte { return compile(t, counterSource) }

// peerPackage is the counter with other code bytes, hence another address.
func peerPackage(t *testing.T) []byte {
	return compile(t, counterSource+"\nfunc Peer() bool { return true }\n")
}

func open(t *testing.T) *contract.Runtime {
	t.Helper()
	rt, err := contract.Open(context.Background(), contract.Config{CacheDir: t.TempDir(), MaxGas: 5_000_000, Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	return rt
}

type execContext struct{ height uint64 }

func (execContext) Parent() core.Block          { return nil }
func (execContext) Candidate() core.Block       { return nil }
func (execContext) History() model.BlockHistory { return nil }
func (c execContext) Height() uint64            { return c.height }
func (execContext) Timestamp() int64            { return 1_700_000_000 }

// host buffers events and checkpoints them together with the journal, as the
// cap/contract Host contract requires; the runtime only emits on success.
type host struct {
	j      capstate.Journal
	ctx    execContext
	events []capcontract.Event
}

func (h *host) State() capstate.Journal         { return h.j }
func (h *host) Context() model.ExecutionContext { return h.ctx }
func (h *host) Emit(_ context.Context, e capcontract.Event) error {
	h.events = append(h.events, e)
	return nil
}

func newHost(t *testing.T, state map[string][]byte, height uint64) *host {
	t.Helper()
	f, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	base, err := journal.FromStateReader(core.NewMapState(state, ""))
	if err != nil {
		t.Fatal(err)
	}
	j, err := f.New(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	return &host{j: j, ctx: execContext{height}}
}

// commit applies the journal's change set the way a Committer would.
func commit(t *testing.T, state map[string][]byte, h *host) map[string][]byte {
	t.Helper()
	ch, err := h.j.Changes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	next := map[string][]byte{}
	for k, v := range state {
		next[k] = v
	}
	for k, v := range ch.Writes {
		next[k] = v
	}
	for _, k := range ch.Deletes {
		delete(next, k)
	}
	return next
}

func input(t *testing.T, fn string, args ...any) []byte {
	t.Helper()
	in, err := contract.EncodeCall(fn, args...)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func call(t *testing.T, rt *contract.Runtime, h *host, address core.ID, budget uint64, fn string, args ...any) capcontract.Result {
	t.Helper()
	res, err := rt.Execute(context.Background(), capcontract.Request{Caller: "alice", Contract: address, Input: input(t, fn, args...), Budget: budget}, h)
	if err != nil {
		t.Fatalf("%s: %v", fn, err)
	}
	return res
}

func decode[T any](t *testing.T, r capcontract.Result) T {
	t.Helper()
	var v T
	if r.Status != capcontract.Success {
		t.Fatalf("status %d", r.Status)
	}
	if err := contract.DecodeOutput(r.Output, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDeployCallCommitAndReopen(t *testing.T) {
	ctx := context.Background()
	rt := open(t)
	state := map[string][]byte{}
	h := newHost(t, state, 7)
	address, err := rt.Deploy(ctx, h.j, counterPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	// Same-journal deploy then call: code is read from uncommitted state.
	if got := decode[int64](t, call(t, rt, h, address, 1_000_000, "Add", int64(10), int64(32))); got != 42 {
		t.Fatalf("Add = %d", got)
	}
	r := call(t, rt, h, address, 1_000_000, "Incr", int64(5))
	if got := decode[int64](t, r); got != 5 || r.Used == 0 || r.Used > 1_000_000 {
		t.Fatalf("Incr = %d used %d", got, r.Used)
	}
	if got := decode[uint64](t, call(t, rt, h, address, 1_000_000, "Height")); got != 7 {
		t.Fatalf("Height = %d", got)
	}
	var event struct {
		Name   string            `json:"name"`
		Fields map[string]string `json:"fields"`
	}
	if len(h.events) != 1 || h.events[0].Kind != contract.EventKind+"incr" || wirecodec.Unmarshal(h.events[0].Data, &event) != nil || event.Fields["sender"] != "alice" {
		t.Fatalf("events %+v", h.events)
	}

	// Rollback is the chain's choice: discarding the journal leaves no trace.
	if r := call(t, rt, newHost(t, state, 8), address, 1_000_000, "Count"); r.Status != capcontract.Revert {
		t.Fatalf("uncommitted deployment visible: %+v", r)
	}

	// Commit, then reopen with an empty cache: code is restored from chain state.
	state = commit(t, state, h)
	for k := range state {
		if len(k) < len(contract.Prefix) || k[:len(contract.Prefix)] != contract.Prefix {
			t.Fatalf("key outside runtime prefix: %q", k)
		}
	}
	fresh := open(t)
	h2 := newHost(t, state, 9)
	if got := decode[int64](t, call(t, fresh, h2, address, 1_000_000, "Count")); got != 5 {
		t.Fatalf("Count after reopen = %d", got)
	}
	if got := decode[int64](t, call(t, fresh, h2, address, 1_000_000, "Incr", int64(1))); got != 6 {
		t.Fatalf("Incr after reopen = %d", got)
	}
}

func TestFailuresRollBackInvocation(t *testing.T) {
	ctx := context.Background()
	rt := open(t)
	h := newHost(t, map[string][]byte{}, 1)
	address, err := rt.Deploy(ctx, h.j, counterPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	decode[int64](t, call(t, rt, h, address, 1_000_000, "Incr", int64(3)))
	before, err := h.j.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	events := len(h.events)

	if r := call(t, rt, h, address, 1_000_000, "Fail", int64(99)); r.Status != capcontract.Revert || r.Used > 1_000_000 {
		t.Fatalf("Fail: %+v", r)
	}
	if r := call(t, rt, h, address, 200_000, "Burn"); r.Status != capcontract.OutOfGas || r.Used != 200_000 {
		t.Fatalf("Burn: %+v", r)
	}
	if r := call(t, rt, h, address, 1_000_000, "Missing"); r.Status != capcontract.Revert {
		t.Fatalf("unknown function: %+v", r)
	}
	if r := call(t, rt, h, core.ID("contract_00"), 1_000_000, "Count"); r.Status != capcontract.Revert {
		t.Fatalf("undeployed: %+v", r)
	}
	if r := call(t, rt, h, address, 0, "Count"); r.Status != capcontract.OutOfGas || r.Used != 0 {
		t.Fatalf("zero budget: %+v", r)
	}
	// Nested call whose callee succeeds is still undone by the caller's revert
	// only when the caller fails; a successful relay commits both.
	if r := call(t, rt, h, address, 2_000_000, "Relay", string(address), int64(4)); r.Status != capcontract.Revert {
		t.Fatalf("reentrant relay: %+v", r)
	}
	peer, err := rt.Deploy(ctx, h.j, peerPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[int64](t, call(t, rt, h, address, 2_000_000, "Relay", string(peer), int64(4))); got != 4 {
		t.Fatalf("Relay = %d", got)
	}
	nonCanonical := append(input(t, "Count"), ' ')
	if r, err := rt.Execute(ctx, capcontract.Request{Caller: "alice", Contract: address, Input: nonCanonical, Budget: 1000}, h); err != nil || r.Status != capcontract.Revert {
		t.Fatalf("non-canonical input: %+v %v", r, err)
	}
	if r, err := rt.Execute(ctx, capcontract.Request{Caller: "alice", Contract: address, Code: "00", Input: input(t, "Count"), Budget: 1000}, h); err != nil || r.Status != capcontract.Revert {
		t.Fatalf("code mismatch: %+v %v", r, err)
	}

	after, err := h.j.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[int64](t, call(t, rt, h, address, 1_000_000, "Count")); got != 3 {
		t.Fatalf("Count = %d", got)
	}
	if !reflect.DeepEqual(before.Deletes, after.Deletes) {
		t.Fatal("failures deleted state")
	}
	if len(h.events) != events+1 { // only Relay's nested Incr logs; failures log nothing
		t.Fatalf("events after failures: %d, want %d", len(h.events), events+1)
	}
}

func TestLocalFaultLeavesJournalUnchanged(t *testing.T) {
	rt := open(t)
	h := newHost(t, map[string][]byte{}, 1)
	address, err := rt.Deploy(context.Background(), h.j, counterPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := h.j.Changes(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rt.Execute(ctx, capcontract.Request{Caller: "alice", Contract: address, Input: input(t, "Incr", int64(1)), Budget: 1_000_000}, h); err == nil {
		t.Fatal("canceled execution must be a local fault, not an agreed result")
	}
	after, _ := h.j.Changes(context.Background())
	if !reflect.DeepEqual(before, after) {
		t.Fatal("local fault mutated journal")
	}
}

func TestDeployRejections(t *testing.T) {
	ctx := context.Background()
	rt := open(t)
	h := newHost(t, map[string][]byte{}, 1)
	p := counterPackage(t)
	if _, err := rt.Deploy(ctx, h.j, p); err != nil {
		t.Fatal(err)
	}
	// One package has one address per chain: no second instance, upgrade or
	// replacement.
	if _, err := rt.Deploy(ctx, h.j, p); !errors.Is(err, contract.ErrRejected) {
		t.Fatalf("redeploy: %v", err)
	}
	tampered := bytes.Clone(p)
	tampered[len(tampered)-1] ^= 1
	before, _ := h.j.Changes(ctx)
	for name, bad := range map[string][]byte{"tampered": tampered, "truncated": p[:40], "empty": nil} {
		if _, err := rt.Deploy(ctx, h.j, bad); !errors.Is(err, contract.ErrRejected) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	after, _ := h.j.Changes(ctx)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("rejected deployment mutated journal")
	}
}

// TestReplayIsDeterministic replays one block of transactions on independent
// runtimes with independent caches and requires identical results and state.
func TestReplayIsDeterministic(t *testing.T) {
	type outcome struct {
		Address core.ID
		Results []capcontract.Result
		Events  []capcontract.Event
		Changes capstate.Changes
	}
	replay := func() outcome {
		ctx := context.Background()
		rt := open(t)
		h := newHost(t, map[string][]byte{}, 42)
		address, err := rt.Deploy(ctx, h.j, counterPackage(t))
		if err != nil {
			t.Fatal(err)
		}
		peer, err := rt.Deploy(ctx, h.j, peerPackage(t))
		if err != nil {
			t.Fatal(err)
		}
		var results []capcontract.Result
		for _, step := range []struct {
			fn     string
			budget uint64
			args   []any
		}{{"Incr", 1_000_000, []any{int64(2)}}, {"Fail", 1_000_000, []any{int64(9)}}, {"Burn", 150_000, nil}, {"Relay", 2_000_000, []any{string(peer), int64(3)}}, {"Count", 1_000_000, nil}} {
			results = append(results, call(t, rt, h, address, step.budget, step.fn, step.args...))
		}
		ch, err := h.j.Changes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return outcome{address, results, h.events, ch}
	}
	a, b := replay(), replay()
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("replay diverged:\n%+v\n%+v", a, b)
	}
}

func TestPluginAssembly(t *testing.T) {
	rt, result, err := build.Build[capcontract.Runtime](context.Background(), map[string]any{
		"vm": map[string]any{"use": "contract/vm", "config": map[string]any{"cacheDir": t.TempDir(), "maxGas": 1_000_000, "memoryMB": 64}},
	}, "vm")
	if err != nil {
		t.Fatal(err)
	}
	if rt.Identity() != contract.RuntimeID+"/leases=v2/crosschain=v1/maxGas=1000000/memoryMB=64/maxCallDepth=8" || len(result.Instances) != 1 {
		t.Fatalf("identity %q", rt.Identity())
	}
	if err := rt.(*contract.Runtime).Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func osMkdirTemp() (string, error) { return os.MkdirTemp("", "contract-compile-") }

// TestAddressIsCode checks the code address rule: the address is a function
// of the package alone, identical on every chain, and different code gets a
// different address.
func TestAddressIsCode(t *testing.T) {
	want, err := contract.Address(counterPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	for height := range uint64(3) {
		rt := open(t) // another node or chain: own cache, own state
		h := newHost(t, map[string][]byte{}, height+1)
		got, err := rt.Deploy(context.Background(), h.j, counterPackage(t))
		if err != nil || got != want {
			t.Fatalf("Deploy = %q %v, Address = %q", got, err, want)
		}
	}
	other, err := contract.Address(peerPackage(t))
	if err != nil || other == want {
		t.Fatalf("other code: %q %v", other, err)
	}
}

// testTimeout is the local wall-clock guard of test runtimes: under -race on
// a loaded host, compiling a fresh 4.8 MB module alone can take most of the
// 30 s default. It is not a consensus parameter.
const testTimeout = "5m"
