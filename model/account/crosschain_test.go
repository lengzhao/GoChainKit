package account_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

// pingSource sends Pong calls to its own address on a neighbor and counts
// the Pongs it receives.
const pingSource = `package contract

import (
	"errors"

	"github.com/lengzhao/GoChainKit/contract/crosschain"
	"github.com/lengzhao/vm/contractapi"
)

func Ping(target uint64,n int64)(string,error){return crosschain.Send(target,"",200000,"Pong",n)}
func PingTo(target uint64,contract string)(string,error){return crosschain.Send(target,contract,200000,"Pong",int64(9))}
func PingTwice(target uint64) error {
	if _,err := crosschain.Send(target,"", 200000, "Pong", int64(1)); err != nil {
		return err
	}
	_,err:=crosschain.Send(target,"", 200000, "Pong", int64(2));return err
}
func PingThenFail(target uint64) error {
	crosschain.Send(target,"", 200000, "Pong", int64(1))
	return errors.New("abort")
}
func Pong(n int64) (int64, error) {
	if !crosschain.IsCrossChain() || crosschain.SourceContract()=="" {
		return 0, errors.New("not a cross-chain call")
	}
	if n < 0 {
		contractapi.SetAs(contractapi.OpenObject(""), "pong", int64(-999))
		return 0, errors.New("negative")
	}
	if n == 0 {
		// Forwarding the entire inbound budget leaves nothing for the Send fee.
		_,err:=crosschain.Send(crosschain.SourceShard(),"", 200000, "Pong", int64(1));return 0,err
	}
	v, _, _ := contractapi.GetAs[int64](contractapi.OpenObject(""), "pong")
	v += n
	contractapi.SetAs(contractapi.OpenObject(""), "from", int64(crosschain.SourceShard()))
	return v, contractapi.SetAs(contractapi.OpenObject(""), "pong", v)
}
func Pongs() int64 {
	v, _, _ := contractapi.GetAs[int64](contractapi.OpenObject(""), "pong")
	return v
}
`

var xPlatform = [32]byte{9}

type shardEnv struct {
	height uint64
	block  *shardcap.Block
}

func (shardEnv) Parent() core.Block            { return nil }
func (shardEnv) Candidate() core.Block         { return nil }
func (shardEnv) History() model.BlockHistory   { return nil }
func (e shardEnv) Height() uint64              { return e.height }
func (shardEnv) Timestamp() int64              { return 1_700_000_000 }
func (e shardEnv) ShardBlock() *shardcap.Block { return e.block }

// shardChain is one shard of a seven-shard tree with contracts enabled.
type shardChain struct {
	t      *testing.T
	id     uint64
	engine *account.Engine
	state  map[string][]byte
	key    ed25519.PrivateKey
	nonce  uint64
	slot   uint64
}

func newShard(t *testing.T, id uint64, gas account.GasSchedule, native ...account.GoContract) *shardChain {
	t.Helper()
	return newSourceShard(t, id, gas, nil, nil, native...)
}
func newSourceShard(t *testing.T, id uint64, gas account.GasSchedule, source *account.SourceConfig, resolver account.SourceResolver, native ...account.GoContract) *shardChain {
	t.Helper()
	rt, err := contract.Open(context.Background(), contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	journals, _ := journal.New(journal.Config{})
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	e, err := newBoundEngine(account.Config{Network: account.ShardNetwork(xPlatform[:], id),
		Allocations: []assetcap.Allocation{{Address: asset.AddressOf(key.Public().(ed25519.PublicKey)), Amount: assetcap.Units(funds)}},
		Shard:       &account.ShardConfig{Platform: xPlatform[:], ID: id},
		Contracts:   &account.ContractConfig{Source: source, Resolver: resolver, Native: native, Runtime: rt, Journals: journals, Gas: gas}})
	if err != nil {
		t.Fatal(err)
	}
	state, err := e.Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &shardChain{t: t, id: id, engine: e, state: state, key: key, slot: 10}
}

func (c *shardChain) env(credits ...shardcap.Envelope) shardEnv {
	genesis := make([]core.ID, 7)
	for i := range genesis {
		genesis[i] = core.ID(string(make([]byte, 32)))
	}
	l := &shardcap.Layout{Platform: xPlatform, Shard: c.id, Delay: 3, PairMessages: 4, Chains: shardcap.Table(make([]uint64, 7), genesis)}
	inputs, err := shardcap.PrepareMessages(credits)
	if err != nil {
		c.t.Fatal(err)
	}
	return shardEnv{height: c.slot, block: &shardcap.Block{Layout: l, Slot: c.slot, Inputs: inputs}}
}

func (c *shardChain) sign(tx account.Transaction) core.Transaction {
	c.t.Helper()
	c.nonce++
	tx.Nonce, tx.Shard = c.nonce, account.ShardID(c.id)
	if err := tx.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err != nil {
		c.t.Fatal(err)
	}
	w, err := account.Wrap(tx, c.engine.Chain())
	if err != nil {
		c.t.Fatal(err)
	}
	return w
}

func (c *shardChain) deploy(pkg []byte) core.Transaction {
	code, _ := account.CompressCode(pkg)
	return c.sign(account.Transaction{MaxFee: assetcap.Units(11_000_000), Call: account.DeployCall(code, 11_000_000)})
}

func (c *shardChain) call(address core.ID, fn string, args ...any) core.Transaction {
	c.t.Helper()
	in, err := contract.EncodeCall(fn, args...)
	if err != nil {
		c.t.Fatal(err)
	}
	to, _ := account.ContractAddress(address)
	return c.sign(account.Transaction{MaxFee: assetcap.Units(2_000_000), Call: account.EncodedCall(to, in, 2_000_000)})
}

// run executes one block at the next slot and commits it.
func (c *shardChain) run(credits []shardcap.Envelope, txs ...core.Transaction) (model.Transition, []*account.Receipt) {
	c.t.Helper()
	out, err := c.try(credits, txs...)
	if err != nil {
		c.t.Fatal(err)
	}
	c.commit(out)
	return out, receipts(c.t, txs, out)
}

func (c *shardChain) try(credits []shardcap.Envelope, txs ...core.Transaction) (model.Transition, error) {
	c.slot++
	return c.engine.ExecuteInContext(context.Background(), core.NewMapState(c.state, ""), txs, c.env(credits...))
}

func (c *shardChain) commit(out model.Transition) {
	c.t.Helper()
	var err error
	if c.state, err = core.ApplyStateChanges(context.Background(), c.state, out.Writes, out.Deletes); err != nil {
		c.t.Fatal(err)
	}
}

// pongs reads the contract's counter with an uncommitted call.
func (c *shardChain) pongs(address core.ID) int64 {
	c.t.Helper()
	nonce, slot := c.nonce, c.slot
	tx := c.call(address, "Pongs")
	out, err := c.try(nil, tx)
	c.nonce, c.slot = nonce, slot
	if err != nil {
		c.t.Fatal(err)
	}
	return output[int64](c.t, receipts(c.t, []core.Transaction{tx}, out)[0])
}

func (c *shardChain) result(m shardcap.Envelope) (account.MessageResult, bool) {
	c.t.Helper()
	r, ok, err := account.ReadMessageResult(context.Background(), core.NewMapState(c.state, ""), m.ID())
	if err != nil {
		c.t.Fatal(err)
	}
	return r, ok
}

func sent(t *testing.T, e *account.Engine, out model.Transition) []shardcap.Envelope {
	t.Helper()
	ms, err := e.OutboundEnvelopes(out.Receipts)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// TestAdjacentContractCalls runs the adjacent call flow between shard 2 and
// its child 4: same code address on both shards with separate state, sends
// with sequence numbers and IDs, forced consumption in a placeholder block,
// failure isolation, a missing target, duplicates and deterministic replay.
func TestAdjacentContractCalls(t *testing.T) {
	src, dst := newShard(t, 2, account.GasSchedule{}), newShard(t, 4, account.GasSchedule{})
	pkg := compile(t, pingSource)
	address, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*shardChain{src, dst} {
		if _, rs := c.run(nil, c.deploy(pkg)); rs[0].Status != account.StatusSuccess || rs[0].Contract != string(address) {
			t.Fatalf("shard %d deploy %+v, want %s", c.id, rs[0], address)
		}
	}

	// Source: one message per Send, numbered within the transaction; a call
	// that fails after sending, or sends to a non-neighbor, sends nothing.
	ping, twice, failed, far := src.call(address, "Ping", uint64(4), int64(5)), src.call(address, "PingTwice", uint64(4)), src.call(address, "PingThenFail", uint64(4)), src.call(address, "Ping", uint64(3), int64(1))
	out, rs := src.run(nil, ping, twice, failed, far)
	if rs[0].Status != account.StatusSuccess || len(rs[0].Messages) != 1 || len(rs[1].Messages) != 2 {
		t.Fatalf("sends %+v %+v", rs[0], rs[1])
	}
	if rs[2].Status != account.StatusRevert || rs[3].Status != account.StatusRevert || len(rs[2].Messages)+len(rs[3].Messages) != 0 {
		t.Fatalf("failed sends %+v %+v", rs[2], rs[3])
	}
	if rs[0].GasUsed < contract.CrossChainSendGas+200_000 {
		t.Fatalf("send gas %d not charged", rs[0].GasUsed)
	}
	msgs := sent(t, src.engine, out)
	if len(msgs) != 3 {
		t.Fatalf("%d messages", len(msgs))
	}
	var sentID string
	if err := contract.DecodeOutput(rs[0].Output, &sentID); err != nil || sentID != fmt.Sprintf("%x", msgs[0].ID()) {
		t.Fatalf("Send ID %q: %v", sentID, err)
	}
	ids := map[[32]byte]bool{}
	for i, m := range msgs {
		c, err := shardcap.DecodeCall(m.Payload)
		if err != nil || m.Origin != 2 || m.Dst != 4 || m.NextHop != 4 || c.Gas != 200_000 || account.ContractID(c.Contract) != address {
			t.Fatalf("message %d: %+v %+v %v", i, m, c, err)
		}
		if want := []uint32{0, 0, 1}[i]; m.Seq != want {
			t.Fatalf("message %d seq %d", i, m.Seq)
		}
		if _, found := src.result(m); found {
			t.Fatal("source wrote a result")
		}
		ids[m.ID()] = true
	}
	if len(ids) != 3 || msgs[1].OriginTx != msgs[2].OriginTx {
		t.Fatal("message IDs must differ by transaction and sequence")
	}

	// Target: a placeholder block consumes every message before user transactions.
	before := dst.state
	out, _ = dst.run(msgs)
	for _, m := range msgs {
		if r, ok := dst.result(m); !ok || r.Status != account.CallSuccess || r.GasUsed == 0 {
			t.Fatalf("result %+v %v", r, ok)
		}
	}
	if got := dst.pongs(address); got != 8 {
		t.Fatalf("shard 4 pongs %d, want 8", got)
	}
	if got := src.pongs(address); got != 0 {
		t.Fatalf("shard 2 state touched: %d", got)
	}
	// Replay from the same parent is identical.
	again, err := dst.engine.ExecuteInContext(context.Background(), core.NewMapState(before, ""), nil, dst.env(msgs...).at(dst.slot))
	if err != nil || !reflect.DeepEqual(again, out) {
		t.Fatalf("replay diverged: %v", err)
	}
	// Each message is consumed once on a branch.
	if _, err := dst.try(msgs[:1]); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("second consumption: %v", err)
	}

	// Failure isolation: a failing call rolls back alone; an underfunded send exhausts
	// the delivered call; later messages still run.
	bad := callEnvelope(2, 4, 50, 0, address, "Pong", int64(-1))
	derive := callEnvelope(2, 4, 51, 0, address, "Pong", int64(0))
	good := callEnvelope(2, 4, 52, 0, address, "Pong", int64(10))
	dst.run([]shardcap.Envelope{bad, derive, good})
	for m, want := range map[*shardcap.Envelope]string{&bad: account.CallFailed, &derive: account.CallOutOfGas, &good: account.CallSuccess} {
		if r, ok := dst.result(*m); !ok || r.Status != want {
			t.Fatalf("result %+v %v, want %s", r, ok, want)
		}
	}
	if got := dst.pongs(address); got != 18 {
		t.Fatalf("pongs after failures %d, want 18", got)
	}
	// Same address on a neighbor that never deployed it: consumed, failed.
	leaf := newShard(t, 5, account.GasSchedule{})
	lost := callEnvelope(2, 5, 60, 0, address, "Pong", int64(1))
	leaf.run([]shardcap.Envelope{lost})
	if r, ok := leaf.result(lost); !ok || r.Status != account.CallFailed {
		t.Fatalf("undeployed target %+v %v", r, ok)
	}
	// A user cannot call the cross-chain entry point.
	if _, rs := dst.run(nil, dst.call(address, "Pong", int64(1))); rs[0].Status != account.StatusRevert {
		t.Fatalf("local Pong %+v", rs[0])
	}
}

// TestCrossChainBudget: the source admits call gas toward one neighbor only
// up to CrossGas per block and fails the overflowing transaction; a target
// rejects a source block over the budget.
func TestCrossChainBudget(t *testing.T) {
	gas := account.GasSchedule{CrossGas: 450_000}
	src := newShard(t, 2, gas)
	pkg := compile(t, pingSource)
	address, _ := contract.Address(pkg)
	src.run(nil, src.deploy(pkg))
	txs := []core.Transaction{src.call(address, "Ping", uint64(4), int64(1)), src.call(address, "Ping", uint64(4), int64(2)), src.call(address, "Ping", uint64(4), int64(3)), src.call(address, "Ping", uint64(1), int64(4))}
	out, rs := src.run(nil, txs...)
	if rs[0].Status != account.StatusSuccess || rs[1].Status != account.StatusSuccess || rs[2].Status != account.StatusRevert || rs[3].Status != account.StatusSuccess {
		t.Fatalf("budget statuses %s %s %s %s", rs[0].Status, rs[1].Status, rs[2].Status, rs[3].Status)
	}
	if n := len(sent(t, src.engine, out)); n != 3 {
		t.Fatalf("%d messages", n)
	}
	// The next block has a fresh budget.
	if _, rs = src.run(nil, src.call(address, "Ping", uint64(4), int64(1))); rs[0].Status != account.StatusSuccess {
		t.Fatalf("next block %+v", rs[0])
	}
	// The message quota (PairMessages 4) is shared with transfers.
	src2 := newShard(t, 2, account.GasSchedule{})
	src2.run(nil, src2.deploy(pkg))
	var many []core.Transaction
	for range 5 {
		many = append(many, src2.call(address, "Ping", uint64(4), int64(1)))
	}
	_, rs = src2.run(nil, many...)
	if rs[3].Status != account.StatusSuccess || rs[4].Status != account.StatusRevert {
		t.Fatalf("quota %s %s", rs[3].Status, rs[4].Status)
	}

	dst := newShard(t, 4, gas)
	over := []shardcap.Envelope{callEnvelope(2, 4, 1, 0, address, "Pong", int64(1)), callEnvelope(2, 4, 2, 0, address, "Pong", int64(1)), callEnvelope(2, 4, 3, 0, address, "Pong", int64(1))}
	if _, err := dst.try(over); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("target accepted calls over budget: %v", err)
	}
}

func callEnvelope(origin, dst uint64, tag byte, seq uint32, address core.ID, fn string, args ...any) shardcap.Envelope {
	in, _ := contract.EncodeCall(fn, args...)
	to, _ := account.ContractAddress(address)
	return shardcap.Envelope{Version: shardcap.EnvelopeVersion, Platform: xPlatform, Origin: origin, OriginTx: [32]byte{tag}, Seq: seq,
		Dst: dst, NextHop: dst, Payload: shardcap.Call{From: to, Contract: to, Gas: 200_000, Input: in}.Encode()}
}

func (e shardEnv) at(slot uint64) shardEnv { e.height, e.block.Slot = slot, slot; return e }

func TestExplicitRemoteContract(t *testing.T) {
	src, dst := newShard(t, 2, account.GasSchedule{}), newShard(t, 4, account.GasSchedule{})
	a := compile(t, pingSource)
	b := compile(t, strings.Replace(pingSource, "v += n", "v += n + 1", 1))
	from, err := contract.Address(a)
	if err != nil {
		t.Fatal(err)
	}
	to, err := contract.Address(b)
	if err != nil || from == to {
		t.Fatal("distinct contracts required", err)
	}
	src.run(nil, src.deploy(a))
	dst.run(nil, dst.deploy(b))
	out, rs := src.run(nil, src.call(from, "PingTo", uint64(4), string(to)), src.call(from, "PingTo", uint64(4), string(account.ContractID(system.CrossShard.Address()))))
	msgs := sent(t, src.engine, out)
	if len(msgs) != 1 || rs[1].Status != account.StatusRevert {
		t.Fatalf("expected only VM call: %v", rs)
	}
	c, err := shardcap.DecodeCall(msgs[0].Payload)
	if err != nil || account.ContractID(c.From) != from || account.ContractID(c.Contract) != to {
		t.Fatal("wrong endpoints", err)
	}
	dst.run(msgs)
	if got := dst.pongs(to); got != 10 {
		t.Fatal("wrong remote result", got)
	}
}

func TestShardQueryAndInboundGas(t *testing.T) {
	id := system.SystemContract(8)
	native := account.GoContract{ID: id, Version: "1", Methods: map[string]account.GoMethod{
		"Spend": {Gas: 3, Run: func(g *account.GoContext, args []string) (string, error) {
			if args[0] == "Exhaust" {
				_ = g.Set("spent", []byte{1})
				_ = g.Charge(^uint64(0))
				return "ignored", nil
			}
			if args[0] == "Read" {
				_, ok, err := g.Get("spent")
				if ok {
					t.Fatal("inbound write survived")
				}
				return "ok", err
			}
			if args[0] == "Large" {
				_ = g.Charge(10000)
			}
			return "", errors.New("reject")
		}},
	}}
	src, dst := newShard(t, 2, account.GasSchedule{}, native), newShard(t, 4, account.GasSchedule{}, native)
	pkg := compile(t, `package contract
import (
 "github.com/lengzhao/GoChainKit/contract/crosschain"
 "github.com/lengzhao/vm/contractapi"
)
func Where()uint64{if crosschain.IsNeighbor(4){return crosschain.ShardID()};return 0}
func Send()(string,error){return crosschain.Send(4,"",200000,"Spend","Exhaust")}
func Spend(s string)(string,error){return contractapi.CallAs[string]("go:8","Spend",s)}
`)
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*shardChain{src, dst} {
		c.run(nil, c.deploy(pkg))
	}
	a, _ := account.ContractAddress(addr)
	in, _ := contract.EncodeCall("Where")
	r, err := src.engine.QueryCall(t.Context(), core.NewMapState(src.state, ""), src.env(), account.EncodedCall(a, in, 200000))
	var n uint64
	if err != nil || r.Status != account.StatusSuccess || contract.DecodeOutput(r.Output, &n) != nil || n != 2 {
		t.Errorf("query got %d %v %v", n, r.Status, err)
	}
	out, rs := src.run(nil, src.call(addr, "Spend", "Small"), src.call(addr, "Spend", "Large"), src.call(addr, "Send"))
	if rs[0].Status != account.StatusRevert || rs[1].Status != account.StatusRevert || rs[1].GasUsed != rs[0].GasUsed+10000 {
		t.Errorf("gas %d vs %d", rs[0].GasUsed, rs[1].GasUsed)
	}
	ms := sent(t, src.engine, out)
	if len(ms) != 1 {
		t.Fatal(rs)
	}
	dst.run(ms)
	if got, ok := dst.result(ms[0]); !ok || got.Status != account.CallOutOfGas || got.GasUsed != 200000 {
		t.Errorf("inbound %+v", got)
	}
	dst.run(nil, dst.call(addr, "Spend", "Read"))
	fault := callEnvelope(2, 4, 98, 0, addr, "Spend", "Read")
	_, err = dst.engine.ExecuteInContext(t.Context(), brokenNativeReader{core.NewMapState(dst.state, "")}, nil, dst.env(fault))
	if !errors.Is(err, errNativeRead) {
		t.Fatalf("inbound storage fault became a receipt: %v", err)
	}
}

type brokenNativeReader struct{ core.StateReader }

var errNativeRead = errors.New("native storage failure")

func (r brokenNativeReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	if bytes.HasPrefix(key, []byte("contract/go/")) {
		return nil, errNativeRead
	}
	return r.StateReader.Get(ctx, key)
}

func TestTypedNativeCalls(t *testing.T) {
	a, b := system.SystemContract(8), system.SystemContract(9)
	type request struct {
		Amount assetcap.Amount
		Owner  assetcap.Address
	}
	first := account.GoContract{ID: a, Version: "1", Methods: map[string]account.GoMethod{
		"Run": account.TypedMethod(2, func(g *account.GoContext, n uint64) (uint64, error) {
			v, err := account.CallAs[assetcap.Amount](g, b.Address(), "Echo", request{assetcap.Units(n), g.Address()})
			if err != nil || v != assetcap.Units(n) {
				return 0, errors.New("typed echo failed")
			}
			if _, err := account.CallAs[system.Supply](g, system.Treasury.Address(), "GetSupply"); err != nil {
				return 0, err
			}
			return n, nil
		}),
		"Forward": account.TypedMethod(2, func(g *account.GoContext, n uint64) (uint64, error) {
			_, err := account.CallAs[assetcap.Amount](g, system.Asset.Address(), "Collect", assetcap.Units(n))
			if err != nil {
				return 0, err
			}
			for _, part := range []uint64{1, n - 1} {
				_, err = account.CallAs[[]byte](g, system.CrossShard.Address(), "Transfer", system.TransferArgs{Amount: assetcap.Units(part), To: b.Address(), DstShard: 4})
				if err != nil {
					return 0, err
				}
			}
			if n == 2 {
				return 0, errors.New("rollback after sending")
			}
			return n, err
		}),
	}}
	second := account.GoContract{ID: b, Version: "1", Methods: map[string]account.GoMethod{
		"Echo": account.TypedMethod(4, func(g *account.GoContext, q request) (assetcap.Amount, error) {
			if q.Owner != g.Caller() || g.Caller() != a.Address() {
				return assetcap.Amount{}, errors.New("caller")
			}
			return q.Amount, nil
		}),
		"Double": account.TypedMethod(3, func(g *account.GoContext, n uint64) (uint64, error) { return 2 * n, nil }),
	}}
	src := newShard(t, 2, account.GasSchedule{}, first, second)
	pkg := compile(t, `package contract
import "github.com/lengzhao/vm/contractapi"
func Relay(n uint64)(uint64,error){return contractapi.CallAs[uint64]("go:9","Double",n)}
func Supply()([]byte,error){return contractapi.CallAs[[]byte]("go:3","GetSupply")}
`)
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	src.run(nil, src.deploy(pkg))
	_, rs := src.run(nil, src.call(account.ContractID(a.Address()), "Run", uint64(5)), src.call(addr, "Relay", uint64(8)), src.call(addr, "Supply"))
	for i, want := range []uint64{5, 16} {
		var n uint64
		if rs[i].Status != account.StatusSuccess || contract.DecodeOutput(rs[i].Output, &n) != nil || n != want {
			t.Fatal(i, rs[i], n)
		}
	}
	var supply []byte
	if rs[0].GasUsed != 7 || rs[2].Status != account.StatusSuccess || contract.DecodeOutput(rs[2].Output, &supply) != nil || len(supply) == 0 {
		t.Fatal(rs[0], rs[2])
	}
	forward := func(n uint64) core.Transaction {
		raw, err := contract.EncodeCall("Forward", n)
		if err != nil {
			t.Fatal(err)
		}
		return src.sign(account.Transaction{MaxFee: assetcap.Units(10), Allowance: assetcap.Units(n), Call: account.EncodedCall(a.Address(), raw, 10)})
	}
	out, rs := src.run(nil, forward(2), forward(3))
	ms := sent(t, src.engine, out)
	if rs[0].Status != account.StatusRevert || len(rs[0].Messages) != 0 || rs[1].Status != account.StatusSuccess || len(ms) != 2 || ms[0].Seq != 0 || ms[1].Seq != 1 || ms[0].ID() == ms[1].ID() {
		t.Fatal(rs[0], rs[1], len(ms))
	}
	dst := newShard(t, 4, account.GasSchedule{})
	dst.run(ms)
	bal, err := account.Balance(t.Context(), core.NewMapState(dst.state, ""), b.Address())
	if err != nil || bal != assetcap.Units(3) {
		t.Fatal(bal, err)
	}
	flow, err := account.ReadSupply(t.Context(), core.NewMapState(src.state, ""))
	if err != nil || flow.Out != assetcap.Units(3) {
		t.Fatal(flow, err)
	}
}

func TestInboundSend(t *testing.T) {
	a, b, c := newShard(t, 4, account.GasSchedule{}), newShard(t, 2, account.GasSchedule{}), newShard(t, 5, account.GasSchedule{})
	pkg := compile(t, pingSource+`
func Start() (string,error) {return crosschain.Send(2,"",700000,"Relay")}
func Relay() (string,error) {return crosschain.Send(5,"",200000,"Pong",int64(7))}
`)
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range []*shardChain{a, b, c} {
		chain.run(nil, chain.deploy(pkg))
	}
	first, _ := a.run(nil, a.call(addr, "Start"))
	inputs := sent(t, a.engine, first)
	if len(inputs) != 1 {
		t.Fatal("missing first message")
	}
	before := b.state
	out, err := b.try(inputs)
	if err != nil {
		t.Fatal(err)
	}
	b.commit(out)
	r, ok := b.result(inputs[0])
	if !ok || r.Status != account.CallSuccess || r.GasUsed < contract.CrossChainSendGas+200000 || r.GasUsed > 700000 {
		t.Fatalf("relay result %+v", r)
	}
	children := sent(t, b.engine, out)
	if len(children) != 1 || children[0].Origin != 2 || children[0].Dst != 5 || children[0].OriginTx != inputs[0].ID() || children[0].Seq != 0 {
		t.Fatalf("derived %+v", children)
	}
	again, err := b.engine.ExecuteInContext(t.Context(), core.NewMapState(before, ""), nil, b.env(inputs...).at(b.slot))
	if err != nil || !reflect.DeepEqual(again, out) {
		t.Fatalf("relay replay: %v", err)
	}
	locations, err := b.engine.IndexMessages("block", out.Receipts)
	if err != nil || locations[children[0].ID()].Origin != 2 {
		t.Fatalf("derived index %v %v", locations, err)
	}
	c.run(children)
	if c.pongs(addr) != 7 {
		t.Fatal("missing downstream effect")
	}
	if _, err = b.try(inputs); err == nil {
		t.Fatal("parent consumed twice")
	}
}

// A reverted call must not reserve gas or publish. Successful inbound and
// local calls then contend for exactly the same per-neighbor block budget.
func TestInboundSendBudgetAndOrder(t *testing.T) {
	b := newShard(t, 2, account.GasSchedule{CrossGas: 600_000})
	pkg := compile(t, pingSource)
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	b.run(nil, b.deploy(pkg))
	makeInput := func(tag byte, fn string) shardcap.Envelope {
		m := callEnvelope(4, 2, tag, 0, addr, fn, uint64(5))
		call, err := shardcap.DecodeCall(m.Payload)
		if err != nil {
			t.Fatal(err)
		}
		call.Gas = 500000
		m.Payload = call.Encode()
		return m
	}
	bad, good := makeInput(1, "PingThenFail"), makeInput(2, "PingTwice")
	bad.Origin = 1
	local := b.call(addr, "Ping", uint64(5), int64(3))
	over := b.call(addr, "Ping", uint64(5), int64(4))
	env := b.env(bad, good)
	out, err := b.engine.ExecuteInContext(t.Context(), core.NewMapState(b.state, ""), []core.Transaction{local, over}, env)
	if err != nil {
		t.Fatal(err)
	}
	b.commit(out)
	if r, ok := b.result(bad); !ok || r.Status != account.CallFailed {
		t.Fatalf("reverted: %+v", r)
	}
	if r, ok := b.result(good); !ok || r.Status != account.CallSuccess || r.GasUsed < 2*(contract.CrossChainSendGas+200000) {
		t.Fatalf("double send: %+v", r)
	}
	if len(out.Receipts) != 3 || out.Receipts[0].TransactionID != local.ID() || !b.engine.IsBlockReceipt(out.Receipts[2]) {
		t.Fatalf("bad receipt order")
	}
	failed, err := account.DecodeReceipt(out.Receipts[1].Data)
	if err != nil || failed.Status != account.StatusRevert || len(failed.Messages) != 0 {
		t.Fatalf("overspent shared gas %+v %v", failed, err)
	}
	ms := sent(t, b.engine, out)
	if len(ms) != 3 || ms[0].OriginTx != good.ID() || ms[1].OriginTx != good.ID() || ms[1].Seq != 1 || core.ID(ms[2].OriginTx[:]) != local.ID() {
		t.Fatal("outbound order or identity")
	}
	for i, m := range ms {
		if !bytes.Equal(env.block.Output.Lists[shardcap.Right][i], m.Encode()) {
			t.Fatal("cold reconstruction differs")
		}
	}
}
