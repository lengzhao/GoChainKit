package account_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/GoChainKit/tests/wiretest"
)

const network = "gck-test/shard-3"
const funds = 1_000_000_000_000

const counterSource = `package contract

import (
	"errors"
	"github.com/lengzhao/vm/contractapi"
)

func Incr(n int64) (int64, error) {
	v, _, err := contractapi.GetAs[int64](contractapi.DefaultObject(), "count")
	if err != nil {
		return 0, err
	}
	v += n
	if err := contractapi.SetAs(contractapi.DefaultObject(), "count", v); err != nil {
		return 0, err
	}
	contractapi.Log("incr", "by", n, "sender", contractapi.Sender())
	return v, nil
}
func Count() int64 {
	v, _, _ := contractapi.GetAs[int64](contractapi.DefaultObject(), "count")
	return v
}
func Height() uint64 { return contractapi.BlockHeight() }
func Fail(n int64) error {
	contractapi.SetAs(contractapi.DefaultObject(), "count", n)
	contractapi.Log("fail")
	return errors.New("boom")
}
func Burn() int64 {
	contractapi.DefaultObject().Set("burn", []byte("x"))
	s := int64(0)
	for i := int64(0); i < 100000000; i++ {
		s += i
	}
	return s
}
func Erase() {
	contractapi.DefaultObject().Delete("count")
}

// Nested writes, logs and calls a peer successfully, then ignores a failing
// nested call. The vm fails the whole call tree, so nothing may survive.
func Nested(peer string) int64 {
	contractapi.SetAs(contractapi.DefaultObject(), "count", int64(100))
	contractapi.Log("outer")
	contractapi.CallAs[int64](peer, "Incr", int64(1))
	contractapi.CallAs[int64](peer, "Fail", int64(7))
	return 1
}

// NestedOK is Nested without the failing call; it must commit both contracts.
func NestedOK(peer string) int64 {
	contractapi.SetAs(contractapi.DefaultObject(), "count", int64(100))
	contractapi.Log("outer")
	contractapi.CallAs[int64](peer, "Incr", int64(1))
	return 1
}
`

var (
	compileMu sync.Mutex
	compiled  = map[string][]byte{}
)

// compile builds each source once per test binary.
func compile(t *testing.T, source string) []byte {
	t.Helper()
	compileMu.Lock()
	defer compileMu.Unlock()
	if p, ok := compiled[source]; ok {
		return p
	}
	dir, err := os.MkdirTemp("", "account-contract-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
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

type chain struct {
	t      *testing.T
	engine *account.Engine
	state  map[string][]byte
	key    ed25519.PrivateKey
	sender assetcap.Address
	nonce  uint64
	height uint64
}

func newEngine(t *testing.T, gas account.GasSchedule, native ...account.GoContract) *account.Engine {
	t.Helper()
	rt, err := contract.Open(context.Background(), contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	journals, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	e, err := newBoundEngine(account.Config{Network: network, Allocations: []assetcap.Allocation{{Address: asset.AddressOf(key.Public().(ed25519.PublicKey)), Amount: assetcap.Units(funds)}},
		Contracts: &account.ContractConfig{Native: native, Runtime: rt, Journals: journals, Gas: gas}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newChain(t *testing.T, native ...account.GoContract) *chain {
	t.Helper()
	e := newEngine(t, account.GasSchedule{}, native...)
	state, err := e.Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	return &chain{t: t, engine: e, state: state, key: key, sender: asset.AddressOf(key.Public().(ed25519.PublicKey))}
}

func (c *chain) sign(tx account.Transaction) core.Transaction {
	c.t.Helper()
	c.nonce++
	tx.Nonce = c.nonce
	if err := tx.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err != nil {
		c.t.Fatal(err)
	}
	w, err := account.Wrap(tx, c.engine.Chain())
	if err != nil {
		c.t.Fatal(err)
	}
	return w
}

func (c *chain) deploy(limit uint64) core.Transaction {
	c.t.Helper()
	return c.deployPackage(counterPackage(c.t), limit)
}

func (c *chain) deployPackage(pkg []byte, limit uint64) core.Transaction {
	c.t.Helper()
	code, err := account.CompressCode(pkg)
	if err != nil {
		c.t.Fatal(err)
	}
	return c.sign(account.Transaction{MaxFee: assetcap.Units(limit), Call: account.DeployCall(code, limit)})
}

func (c *chain) call(address core.ID, limit uint64, fn string, args ...any) core.Transaction {
	c.t.Helper()
	in, err := contract.EncodeCall(fn, args...)
	if err != nil {
		c.t.Fatal(err)
	}
	to, err := account.ContractAddress(address)
	if err != nil {
		c.t.Fatal(err)
	}
	// MaxFee above the reservation must never be debited.
	return c.sign(account.Transaction{MaxFee: assetcap.Units(limit + 7), Call: account.EncodedCall(to, in, limit)})
}

// address names the code address of pkg.
func (c *chain) address(pkg []byte) core.ID {
	c.t.Helper()
	a, err := contract.Address(pkg)
	if err != nil {
		c.t.Fatal(err)
	}
	return a
}

type execContext struct{ height uint64 }

func (execContext) Parent() core.Block          { return nil }
func (execContext) Candidate() core.Block       { return nil }
func (execContext) History() model.BlockHistory { return nil }
func (c execContext) Height() uint64            { return c.height }
func (execContext) Timestamp() int64            { return 1_700_000_000 }

func execute(t *testing.T, e *account.Engine, state map[string][]byte, height uint64, txs ...core.Transaction) (model.Transition, error) {
	t.Helper()
	return e.ExecuteInContext(context.Background(), core.NewMapState(state, ""), txs, execContext{height})
}

// block executes and commits txs, returning decoded contract receipts (nil
// entries for transfers) and the block fee.
func (c *chain) block(txs ...core.Transaction) ([]*account.Receipt, uint64) {
	c.t.Helper()
	c.height++
	out, err := execute(c.t, c.engine, c.state, c.height, txs...)
	if err != nil {
		c.t.Fatal(err)
	}
	if c.state, err = core.ApplyStateChanges(context.Background(), c.state, out.Writes, out.Deletes); err != nil {
		c.t.Fatal(err)
	}
	return receipts(c.t, txs, out), fee(c.t, out)
}

func receipts(t *testing.T, txs []core.Transaction, out model.Transition) []*account.Receipt {
	t.Helper()
	if len(out.Receipts) != len(txs) {
		t.Fatalf("%d receipts for %d transactions", len(out.Receipts), len(txs))
	}
	var rs []*account.Receipt
	for i, r := range out.Receipts {
		if r.TransactionID != txs[i].ID() {
			t.Fatalf("receipt %d bound to wrong transaction", i)
		}

		d, err := account.DecodeReceipt(r.Data)
		if err != nil {
			t.Fatal(err)
		}
		if d.GasUsed == 0 && d.Contract == "" {
			rs = append(rs, nil)
		} else {
			rs = append(rs, &d)
		}
	}
	return rs
}

func fee(t *testing.T, out model.Transition) uint64 {
	t.Helper()
	f, err := asset.Fees(out)
	if err != nil {
		t.Fatal(err)
	}
	return u64(f)
}

// u64 narrows a test amount; these fixtures stay far below 2^64.
func u64(a assetcap.Amount) uint64 {
	v, ok := a.Uint64()
	if !ok {
		panic("test amount above 2^64")
	}
	return v
}

func (c *chain) account() account.Account {
	c.t.Helper()
	a, err := account.ReadAccount(context.Background(), core.NewMapState(c.state, ""), c.sender)
	if err != nil {
		c.t.Fatal(err)
	}
	return a
}

// count reads a contract's counter with a trial call that is not committed.
func (c *chain) count(address core.ID) int64 {
	c.t.Helper()
	before := c.nonce
	tx := c.call(address, 1_000_000, "Count")
	c.nonce = before
	out, err := execute(c.t, c.engine, c.state, c.height+1, tx)
	if err != nil {
		c.t.Fatal(err)
	}
	return output[int64](c.t, receipts(c.t, []core.Transaction{tx}, out)[0])
}

func output[T any](t *testing.T, r *account.Receipt) T {
	t.Helper()
	var v T
	if r == nil || r.Status != account.StatusSuccess {
		t.Fatalf("receipt %+v", r)
	}
	if err := contract.DecodeOutput(r.Output, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func checkFees(t *testing.T, rs []*account.Receipt, blockFee uint64) uint64 {
	t.Helper()
	var sum uint64
	for _, r := range rs {
		if r == nil {
			continue
		}
		if u64(r.Fee) != r.GasUsed*u64(account.DefaultGasSchedule.GasPrice) || u64(r.Fee)+u64(r.Refund) == 0 {
			t.Fatalf("fee rule violated: %+v", r)
		}
		sum += u64(r.Fee)
	}
	if sum != blockFee {
		t.Fatalf("block fee %d, receipts sum %d", blockFee, sum)
	}
	return sum
}

// Deploy and call in one block: the call sees the uncommitted deployment, the
// address binds network, sender, nonce and package, and fees settle exactly.
func TestDeployAndCallInSameBlock(t *testing.T) {
	c := newChain(t)
	address := c.address(counterPackage(t))
	rs, blockFee := c.block(c.deploy(11_000_000), c.call(address, 1_000_000, "Incr", int64(5)), c.call(address, 1_000_000, "Height"))
	if rs[0].Status != account.StatusSuccess || rs[0].Contract != string(address) || len(rs[0].Events) != 0 {
		t.Fatalf("deploy receipt %+v", rs[0])
	}
	if got := output[int64](t, rs[1]); got != 5 {
		t.Fatalf("Incr = %d", got)
	}
	if len(rs[1].Events) != 1 || rs[1].Events[0].Kind != contract.EventKind+"incr" || !bytes.Contains(rs[1].Events[0].Data, []byte(string(account.SenderID(c.sender)))) {
		t.Fatalf("Incr events %+v", rs[1].Events)
	}
	if got := output[uint64](t, rs[2]); got != 1 {
		t.Fatalf("Height = %d", got)
	}
	spent := checkFees(t, rs, blockFee)
	if a := c.account(); a.Nonce != 3 || u64(a.Balance) != funds-spent {
		t.Fatalf("account %+v, spent %d", a, spent)
	}
	if c.count(address) != 5 {
		t.Fatal("committed counter")
	}
	// Deployment gas is intrinsic and exact: base + compressed bytes + package bytes.
	code, _ := account.CompressCode(counterPackage(t))
	g := account.DefaultGasSchedule
	if want := g.DeployGas + g.ByteGas*uint64(len(code)) + g.StoreByteGas*uint64(len(counterPackage(t))); rs[0].GasUsed != want {
		t.Fatalf("deploy gas %d, want %d", rs[0].GasUsed, want)
	}
}

// Failures keep nonce and fee but leave no contract state or events, and do
// not disturb other transactions of the same block.
func TestFailuresRollBackStateAndEvents(t *testing.T) {
	c := newChain(t)
	address, peer := c.address(counterPackage(t)), c.address(peerPackage(t))
	c.block(c.deploy(11_000_000), c.deployPackage(peerPackage(t), 11_000_000), c.call(address, 1_000_000, "Incr", int64(3)), c.call(peer, 1_000_000, "Incr", int64(10)))
	before := c.account()
	contractKeys := func() map[string]string {
		m := map[string]string{}
		for k, v := range c.state {
			if strings.HasPrefix(k, contract.Prefix) {
				m[k] = string(v)
			}
		}
		return m
	}
	snapshot := contractKeys()

	txs := []core.Transaction{
		c.call(address, 1_000_000, "Fail", int64(99)),                       // revert
		c.call(address, 200_000, "Burn"),                                    // runtime out of gas
		c.call(address, 2_000_000, "Nested", string(peer)),                  // nested failure
		c.call(address, 21_000, "Count"),                                    // intrinsic out of gas
		c.call(account.ContractID(assetcap.Address{1}), 1_000_000, "Count"), // not deployed
		c.call(address, 1_000_000, "Missing"),                               // unknown function
		c.sign(account.Transaction{MaxFee: assetcap.Units(2), Call: account.TransferCall(c.sender, assetcap.Units(1))}), // transfer in between
	}
	rs, blockFee := c.block(txs...)
	want := []string{account.StatusRevert, account.StatusOutOfGas, account.StatusRevert, account.StatusOutOfGas, account.StatusRevert, account.StatusRevert}
	for i, status := range want {
		r := rs[i]
		if r.Status != status || len(r.Events) != 0 || r.Output != nil || r.Contract != "" {
			t.Fatalf("tx %d: %+v, want %s", i, r, status)
		}
		if status == account.StatusOutOfGas && !r.Refund.IsZero() {
			t.Fatalf("tx %d: out of gas must use the whole limit: %+v", i, r)
		}
		if r.Fee == assetcap.Units(0) {
			t.Fatalf("tx %d: failure must still pay gas", i)
		}
	}
	if rs[6] == nil || rs[6].GasUsed != 1 {
		t.Fatal("transfer receipt changed")
	}
	spent := checkFees(t, rs[:6], blockFee-1) + 1
	if a := c.account(); a.Nonce != before.Nonce+7 || u64(a.Balance) != u64(before.Balance)-spent {
		t.Fatalf("account %+v, before %+v, spent %d", a, before, spent)
	}
	if !reflect.DeepEqual(contractKeys(), snapshot) {
		t.Fatal("failed transactions leaked contract state")
	}
	if c.count(address) != 3 || c.count(peer) != 10 {
		t.Fatal("counters changed")
	}

	// A successful delete after failures commits the deletion.
	c.block(c.call(address, 1_000_000, "Erase"))
	if c.count(address) != 0 {
		t.Fatal("erase not committed")
	}
	// Control for the nested case: without the failing call it commits both.
	rs, _ = c.block(c.call(address, 2_000_000, "NestedOK", string(peer)))
	if output[int64](t, rs[0]) != 1 || len(rs[0].Events) != 2 || c.count(address) != 100 || c.count(peer) != 11 {
		t.Fatalf("nested success: %+v", rs[0])
	}
}

func TestDeployFailures(t *testing.T) {
	c := newChain(t)
	code, _ := account.CompressCode(counterPackage(t))
	bad := bytes.Clone(code)
	bad[len(bad)/2] ^= 0xff
	garbage := []byte("not deflate")
	rs, blockFee := c.block(
		c.sign(account.Transaction{MaxFee: assetcap.Units(1_000_000), Call: account.DeployCall(garbage, 1_000_000)}),
		c.sign(account.Transaction{MaxFee: assetcap.Units(15_000_000), Call: account.DeployCall(bad, 15_000_000)}),
		c.deploy(5_000_000), // below intrinsic gas
	)
	for i, status := range []string{account.StatusRevert, account.StatusRevert, account.StatusOutOfGas} {
		if rs[i].Status != status || rs[i].Contract != "" {
			t.Fatalf("deploy %d: %+v", i, rs[i])
		}
	}
	if rs[2].GasUsed != 5_000_000 {
		t.Fatalf("out of gas deploy used %d", rs[2].GasUsed)
	}
	g := account.DefaultGasSchedule
	if rs[0].GasUsed != g.DeployGas+g.ByteGas*uint64(len(garbage)) {
		t.Fatalf("undecodable code charged %d", rs[0].GasUsed)
	}
	checkFees(t, rs, blockFee)
	for k := range c.state {
		if strings.HasPrefix(k, contract.Prefix) {
			t.Fatalf("failed deployment wrote %q", k)
		}
	}
	if c.account().Nonce != 3 {
		t.Fatal("failed deployments must consume nonces")
	}
}

func TestDispositions(t *testing.T) {
	c := newChain(t)
	address := c.address(counterPackage(t))
	c.block(c.deploy(11_000_000))
	ctx := context.Background()
	disposition := func(err error) core.TransactionDisposition {
		var d *core.TransactionError
		if !errors.As(err, &d) {
			t.Fatalf("not a transaction disposition: %v", err)
		}
		return d.Disposition
	}

	// MaxFee above balance is allowed, nonce gap and block gas are deferred.
	rich := c.call(address, 20_000_000, "Count")
	rich = resign(t, c, rich, func(tx *account.Transaction) { tx.MaxFee = assetcap.Units(funds * 2) })
	if _, err := execute(t, c.engine, c.state, 9, rich); err != nil {
		t.Fatalf("unused MaxFee must not be reserved: %v", err)
	}
	c.nonce = 1
	gap := c.call(address, 1_000_000, "Count")
	gap = resign(t, c, gap, func(tx *account.Transaction) { tx.Nonce = 5 })
	if _, err := execute(t, c.engine, c.state, 9, gap); disposition(err) != core.TransactionDeferred {
		t.Fatalf("nonce gap: %v", err)
	}
	c.nonce = 1
	a, b := c.call(address, 20_000_000, "Count"), c.call(address, 20_000_000, "Count")
	if _, err := execute(t, c.engine, c.state, 9, a, b); disposition(err) != core.TransactionDeferred {
		t.Fatalf("block gas: %v", err)
	}
	c.nonce = 0
	old := c.call(address, 1_000_000, "Count")
	if _, err := execute(t, c.engine, c.state, 9, old); disposition(err) != core.TransactionRejected {
		t.Fatalf("consumed nonce: %v", err)
	}
	// Admission applies the same reservation rule.
	if adm, err := c.engine.CheckAdmission(ctx, core.NewMapState(c.state, ""), rich, nil); err != nil || adm.Deferred {
		t.Fatalf("admission with unused MaxFee: %+v %v", adm, err)
	}

	// Malformed contract transactions are invalid before execution.
	in, _ := contract.EncodeCall("Count")
	to, _ := account.ContractAddress(address)
	for name, tx := range map[string]account.Transaction{
		"no fee":     {Call: account.EncodedCall(to, in, 1)},
		"no gas":     {MaxFee: assetcap.Units(1), Call: account.Call{Contract: to, Method: "Call", Args: in}},
		"call no to": {MaxFee: assetcap.Units(1), Call: account.Call{Method: "Call", Args: in, GasLimit: 1}},
		"bad method": {MaxFee: assetcap.Units(1), Call: account.Call{Contract: to, Method: "bad", Args: in, GasLimit: 1}},
	} {
		tx.Nonce = 9
		if err := tx.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err == nil {
			t.Fatalf("%s: signed", name)
		}
	}
	max := account.DefaultGasSchedule.MaxGas
	for name, tx := range map[string]account.Transaction{
		"above max gas":   {MaxFee: assetcap.Units(max + 1), Call: account.EncodedCall(to, in, max+1)},
		"fee below limit": {MaxFee: assetcap.Units(999), Call: account.EncodedCall(to, in, 1000)},
	} {
		tx.Nonce, tx.Shard = 9, account.ShardID(0)
		if err := tx.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err != nil {
			t.Fatal(err)
		}
		w, _ := account.Wrap(tx, c.engine.Chain())
		if err := c.engine.ValidateTransaction(ctx, w); !errors.Is(err, core.ErrInvalidTransaction) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	plain, err := newBoundEngine(account.Config{Network: network})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.ValidateTransaction(ctx, old); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatalf("contract transaction without contract support: %v", err)
	}
}

func resign(t *testing.T, c *chain, tx core.Transaction, edit func(*account.Transaction)) core.Transaction {
	t.Helper()
	v, err := account.Unwrap(tx)
	if err != nil {
		t.Fatal(err)
	}
	edit(&v)
	if err := v.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err != nil {
		t.Fatal(err)
	}
	w, err := account.Wrap(v, c.engine.Chain())
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Replaying committed blocks on a reopened node (fresh runtime, empty code
// cache, state rebuilt from genesis) reproduces every transition exactly, and
// a node that restarts mid-chain continues with identical results.
func TestReplayAfterReopen(t *testing.T) {
	c := newChain(t)
	address, peer := c.address(counterPackage(t)), c.address(peerPackage(t))
	blocks := [][]core.Transaction{
		{c.deploy(11_000_000), c.deployPackage(peerPackage(t), 11_000_000), c.call(address, 1_000_000, "Incr", int64(2))},
		{c.call(address, 1_000_000, "Fail", int64(1)), c.call(address, 2_000_000, "Nested", string(peer)), c.call(peer, 1_000_000, "Incr", int64(4)), c.call(address, 150_000, "Burn")},
		{c.call(address, 1_000_000, "Erase"), c.call(peer, 1_000_000, "Incr", int64(1))},
	}
	run := func(e *account.Engine, state map[string][]byte, from int) ([]model.Transition, map[string][]byte) {
		var outs []model.Transition
		for i := from; i < len(blocks); i++ {
			out, err := execute(t, e, state, uint64(i+1), blocks[i]...)
			if err != nil {
				t.Fatal(err)
			}
			outs = append(outs, out)
			if state, err = core.ApplyStateChanges(context.Background(), state, out.Writes, out.Deletes); err != nil {
				t.Fatal(err)
			}
		}
		return outs, state
	}
	original, final := run(c.engine, c.state, 0)

	reopened := newEngine(t, account.GasSchedule{})
	genesis, _ := reopened.Genesis(context.Background())
	replayed, replayedFinal := run(reopened, genesis, 0)
	if !reflect.DeepEqual(original, replayed) || !reflect.DeepEqual(final, replayedFinal) {
		t.Fatal("replay from genesis diverged")
	}

	// Restart after block 1: a fresh runtime continues from committed state.
	_, afterFirst := run(c.engine, c.state, len(blocks)) // genesis state, nothing run
	first, err := execute(t, c.engine, afterFirst, 1, blocks[0]...)
	if err != nil {
		t.Fatal(err)
	}
	committed, _ := core.ApplyStateChanges(context.Background(), afterFirst, first.Writes, first.Deletes)
	resumed, resumedFinal := run(newEngine(t, account.GasSchedule{}), committed, 1)
	if !reflect.DeepEqual(original[1:], resumed) || !reflect.DeepEqual(final, resumedFinal) {
		t.Fatal("restart mid-chain diverged")
	}
}

// The code address is the deployment address: independent of sender and
// nonce, and a package deploys once per chain (no upgrade or replacement).
func TestDeployCodeAddress(t *testing.T) {
	c := newChain(t)
	want := c.address(counterPackage(t))
	rs, _ := c.block(c.deploy(11_000_000))
	if rs[0].Status != account.StatusSuccess || rs[0].Contract != string(want) {
		t.Fatalf("deploy %+v, want %s", rs[0], want)
	}
	before := c.account()
	rs, _ = c.block(c.deploy(11_000_000))
	if rs[0].Status != account.StatusRevert || rs[0].Contract != "" {
		t.Fatalf("second deployment of the same code: %+v", rs[0])
	}
	if after := c.account(); after.Nonce != before.Nonce+1 || !after.Balance.Less(before.Balance) {
		t.Fatalf("rejected redeploy must still consume nonce and fee: %+v -> %+v", before, after)
	}
	if back, err := account.ContractAddress(want); err != nil || account.ContractID(back) != want {
		t.Fatalf("address mapping: %v", err)
	}
	for _, bad := range []core.ID{"contract_00", core.ID("contract_" + strings.Repeat("A", 64)), "x"} {
		if _, err := account.ContractAddress(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// Transfers keep their encoding and results whether contracts are enabled.
func TestTransfersUnchangedByContracts(t *testing.T) {
	c := newChain(t)
	tx := c.sign(account.Transaction{MaxFee: assetcap.Units(1), Call: account.TransferCall(assetcap.Address{1}, assetcap.Units(5))})
	v, _ := account.Unwrap(tx)
	data, _ := json.Marshal(v)
	for _, field := range []string{"Code", "Input", "Payload", "Kind"} {
		if bytes.Contains(data, []byte(`"`+field+`"`)) {
			t.Fatalf("transfer encoding has %s", field)
		}
	}
	plain, err := newBoundEngine(account.Config{Network: network, Allocations: []assetcap.Allocation{{Address: c.sender, Amount: assetcap.Units(funds)}}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := execute(t, c.engine, c.state, 1, tx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := plain.Execute(context.Background(), core.NewMapState(c.state, ""), []core.Transaction{tx})
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("transfer results differ: %v", err)
	}
	if plain.RequiresExecutionContext() || !c.engine.RequiresExecutionContext() {
		t.Fatal("execution context requirement")
	}
}

func TestCodecAndBinding(t *testing.T) {
	c := newChain(t)
	tx := c.call(c.address(counterPackage(t)), 1_000_000, "Count")
	data, err := c.engine.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	back, err := c.engine.DecodeTransaction(data)
	if err != nil || back.ID() != tx.ID() {
		t.Fatalf("round trip: %v", err)
	}
	deploy := c.deploy(11_000_000)
	if data, err := c.engine.EncodeTransaction(deploy); err != nil || len(data) > account.MaxContractTransactionBytes {
		t.Fatalf("deploy encoding %d bytes: %v", len(data), err)
	} else if back, err := c.engine.DecodeTransaction(data); err != nil || back.ID() != deploy.ID() {
		t.Fatalf("deploy round trip: %v", err)
	}
	// Engines without contracts keep the small transfer size limit.
	plainEngine, _ := newBoundEngine(account.Config{Network: network})
	if data, _ := c.engine.EncodeTransaction(deploy); data != nil {
		if _, err := plainEngine.DecodeTransaction(data); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("plain engine decoded a %d-byte transaction: %v", len(data), err)
		}
	}
	// Explicit zero contract fields are non-canonical for transfers.
	transfer := c.sign(account.Transaction{Call: account.TransferCall(c.sender, assetcap.Units(1))})
	data, _ = c.engine.EncodeTransaction(transfer)
	padded := wiretest.Edit(t, data, uint64(0), "GasLimit")
	if _, err := c.engine.DecodeTransaction(padded); err == nil {
		t.Fatal("non-canonical transfer accepted")
	}

	// The gas schedule and runtime identity are part of the model binding.
	plain, _ := newBoundEngine(account.Config{Network: network})
	other := newEngine(t, account.GasSchedule{CallGas: 30_000})
	versions := map[string]bool{plain.Protocol().Version: true, c.engine.Protocol().Version: true, other.Protocol().Version: true}
	if len(versions) != 3 || plain.Protocol().Version != "1" {
		t.Fatalf("versions %v", versions)
	}
}

// On a sharded chain (protocol.md D4–D8) contract transactions execute on
// their signed Shard, since addresses imply no shard.
// Contract fees are burned into the shard supply audit like transfer fees.
func TestShardedContractRouting(t *testing.T) {
	ctx := context.Background()
	platform := bytes.Repeat([]byte{4}, 32)
	net := account.ShardNetwork(platform, 1)
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	rt, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop(context.Background()) })
	journals, _ := journal.New(journal.Config{})
	e, err := newBoundEngine(account.Config{Network: net, Allocations: []assetcap.Allocation{{Address: sender, Amount: assetcap.Units(funds)}},
		Shard:     &account.ShardConfig{Platform: platform, ID: 1},
		Contracts: &account.ContractConfig{Runtime: rt, Journals: journals}})
	if err != nil {
		t.Fatal(err)
	}
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(tx account.Transaction) core.Transaction {
		t.Helper()
		if err := tx.Sign(ctx, gcked.Key(key), e.Chain()); err != nil {
			t.Fatal(err)
		}
		w, err := account.Wrap(tx, e.Chain())
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	code, _ := account.CompressCode(counterPackage(t))
	misdeclared := sign(account.Transaction{Shard: account.ShardID(2), Nonce: 1, MaxFee: assetcap.Units(11_000_000), Call: account.DeployCall(code, 11_000_000)})
	var wrong *account.WrongShardError
	if err := e.ValidateTransaction(ctx, misdeclared); !errors.As(err, &wrong) || wrong.Expected != 2 {
		t.Fatalf("deploy for another shard: %v", err)
	}
	peer, _ := account.CompressCode(peerPackage(t))
	for i, code := range [][]byte{code, peer} {
		tx := sign(account.Transaction{Shard: account.ShardID(1), Nonce: uint64(i + 1), MaxFee: assetcap.Units(11_000_000), Call: account.DeployCall(code, 11_000_000)})
		out, err := e.ExecuteInContext(ctx, core.NewMapState(state, ""), []core.Transaction{tx}, execContext{1})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := account.DecodeReceipt(out.Receipts[0].Data)
		if r.Status != account.StatusSuccess {
			t.Fatalf("deployment %d: %+v", i, r)
		}
		if state, err = core.ApplyStateChanges(ctx, state, out.Writes, out.Deletes); err != nil {
			t.Fatal(err)
		}
		supply, err := account.ReadSupply(ctx, core.NewMapState(state, ""))
		if err != nil || supply.Burned.Less(r.Fee) {
			t.Fatalf("supply %+v, fee %d: %v", supply, r.Fee, err)
		}
	}
	in, _ := contract.EncodeCall("Count")
	call := account.Transaction{Shard: account.ShardID(1), Nonce: 3, MaxFee: assetcap.Units(1000000), Call: account.EncodedCall(assetcap.Address{1}, in, 1000)}
	raw, err := wirecodec.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.DecodeTransaction(wiretest.Edit(t, raw, 2, "DstShard")); err == nil {
		t.Fatal("accepted DstShard on call")
	}

}

func newBoundEngine(cfg account.Config) (*account.Engine, error) {
	cfg.Signatures = gcked.Verifier{}
	e, err := account.New(cfg)
	if err != nil {
		return nil, err
	}
	return e, e.BindChain(core.ID("chain/" + cfg.Network))
}

// testTimeout is the local wall-clock guard of test runtimes (see
// contract/contract_test.go); not a consensus parameter.
const testTimeout = "5m"

func TestQueryCallReadOnly(t *testing.T) {
	c := newChain(t)
	addr := c.address(counterPackage(t))
	c.block(c.deploy(15000000))
	a, _ := account.ContractAddress(addr)
	query := func(name string, args ...any) account.Receipt {
		raw, err := contract.EncodeCall(name, args...)
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.engine.QueryCall(t.Context(), core.NewMapState(c.state, ""), execContext{1}, account.EncodedCall(a, raw, 1000000))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := query("Incr", int64(7)); r.Status != account.StatusRevert {
		t.Fatalf("query wrote state: %+v", r)
	}
	var n int64
	if r := query("Count"); r.Status != account.StatusSuccess || contract.DecodeOutput(r.Output, &n) != nil || n != 0 || !r.Fee.IsZero() {
		t.Fatal(r, n)
	}
}
func TestAssetBridge(t *testing.T) {
	c := newChain(t)
	pkg := compile(t, `package contract
import "github.com/lengzhao/GoChainKit/contract/asset"
func Charge(first,second string)(string,error){
 if _,err:=asset.Collect(first);err!=nil{return "",err}
 return asset.Collect(second)
}
func Send(to string)(string,error){return asset.Transfer(to,"10")}
`)
	addr := c.address(pkg)
	a, err := account.ContractAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := c.block(c.deployPackage(pkg, 15000000))
	if rs[0].Status != account.StatusSuccess {
		t.Fatal(rs)
	}
	balance := func() assetcap.Amount {
		b, err := account.Balance(t.Context(), core.NewMapState(c.state, ""), a)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct {
		second, status string
		balance        uint64
	}{{"41", account.StatusRevert, 0}, {"40", account.StatusSuccess, 100}} {
		tx := c.call(addr, 1000000, "Charge", "60", tc.second)
		tx = resign(t, c, tx, func(tx *account.Transaction) { tx.Allowance = assetcap.Units(100) })
		before := c.account()
		rs, fees := c.block(tx)
		spent := checkFees(t, rs, fees)
		after := c.account()
		debit := u64(before.Balance) - u64(after.Balance)
		if after.Nonce != before.Nonce+1 || spent > 1000007 || debit != spent+tc.balance || debit > 100+1000007 {
			t.Fatalf("Charge %s: debit=%d fee=%d nonce=%d->%d", tc.second, debit, spent, before.Nonce, after.Nonce)
		}
		if rs[0].Status != tc.status || balance() != assetcap.Units(tc.balance) {
			t.Fatalf("charge %s: %+v balance %v", tc.second, rs[0], balance())
		}
	}
	rs, _ = c.block(c.call(addr, 1000000, "Send", string(account.SenderID(c.sender))))
	if rs[0].Status != account.StatusSuccess || balance() != assetcap.Units(90) {
		t.Fatal(rs[0], balance())
	}
}

func TestMixedCallStack(t *testing.T) {
	a, b := system.SystemContract(8), system.SystemContract(9)
	pkg := compile(t, `package contract
import "github.com/lengzhao/vm/contractapi"
func Relay(s string)(string,error){return contractapi.CallAs[string]("go:9","Echo",s)}
func Loop(s string)(string,error){return contractapi.CallAs[string]("go:8","Start",s)}
`)
	id, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	vm, err := account.ContractAddress(id)
	if err != nil {
		t.Fatal(err)
	}
	c := newChain(t, account.GoContract{ID: a, Version: "1", Methods: map[string]account.GoMethod{
		"Start": {Gas: 3, Run: func(g *account.GoContext, args []string) (string, error) {
			if err := g.Set("key", []byte(args[0])); err != nil {
				return "", err
			}
			if args[0] == "Direct" {
				return g.Call(b.Address(), "Echo", args[0])
			}
			v, _ := g.Call(vm, args[0], args[0])
			return v, nil
		}},
		"Read": {Gas: 1, Run: func(g *account.GoContext, _ []string) (string, error) {
			v, _, err := g.Get("key")
			return string(v), err
		}},
	}}, account.GoContract{ID: b, Version: "1", Methods: map[string]account.GoMethod{
		"Echo": {Gas: 4, Run: func(g *account.GoContext, args []string) (string, error) {
			want := vm
			if args[0] == "Direct" {
				want = a.Address()
			}
			if g.Caller() != want {
				t.Fatal("wrong caller")
			}
			if _, ok, err := g.Get("key"); ok || err != nil {
				t.Fatal("store isolation")
			}
			return args[0], nil
		}},
	}})
	c.block(c.deployPackage(pkg, 15000000))
	for _, s := range []string{"Direct", "Relay", "Loop", "Read"} {
		method, args := "Start", []any{s}
		if s == "Read" {
			method, args = "Read", nil
		}
		rs, _ := c.block(c.call(account.ContractID(a.Address()), 1000000, method, args...))
		r := rs[0]
		if s == "Loop" {
			if r.Status != account.StatusRevert {
				t.Fatal(r)
			}
			continue
		}
		if s == "Direct" && r.GasUsed != 7 {
			t.Fatal(r)
		}
		if s == "Read" {
			s = "Relay"
		}
		var got string
		if r.Status != account.StatusSuccess || contract.DecodeOutput(r.Output, &got) != nil || got != s {
			t.Fatal(s, r, got)
		}
	}
}

func TestGoDepthAndGrant(t *testing.T) {
	var list []account.GoContract
	for id := system.SystemContract(8); id <= 16; id++ {
		list = append(list, account.GoContract{ID: id, Version: "1", Methods: map[string]account.GoMethod{
			"Next": {Gas: 1, Run: func(g *account.GoContext, args []string) (string, error) {
				if args[0] == "Collect" && id == 9 {
					return g.Call(system.Asset.Address(), "Collect", "1")
				}
				if id == 16 {
					return "ok", nil
				}
				return g.Call((id + 1).Address(), "Next", args...)
			}},
		}})
	}
	c := newChain(t, list...)
	for _, tc := range []struct {
		start          system.SystemContract
		action, status string
		limit          uint64
	}{
		{9, "Depth", account.StatusSuccess, 8}, {8, "Depth", account.StatusRevert, 10},
		{9, "Depth", account.StatusOutOfGas, 7}, {8, "Collect", account.StatusRevert, 10}, {9, "Collect", account.StatusSuccess, 10},
	} {
		tx := c.call(account.ContractID(tc.start.Address()), tc.limit, "Next", tc.action)
		tx = resign(t, c, tx, func(tx *account.Transaction) { tx.Allowance = assetcap.Units(1) })
		rs, _ := c.block(tx)
		if rs[0].Status != tc.status {
			t.Fatal(tc, rs[0])
		}
	}
	b, err := account.Balance(t.Context(), core.NewMapState(c.state, ""), system.SystemContract(9).Address())
	if err != nil || b != assetcap.Units(1) {
		t.Fatal(b, err)
	}
}

func TestNativeWithoutVM(t *testing.T) {
	j, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	owner := asset.AddressOf(key.Public().(ed25519.PublicKey))
	id := system.SystemContract(8)
	cfg := account.Config{Network: network, Allocations: []assetcap.Allocation{{Address: owner, Amount: assetcap.Units(funds)}}, Contracts: &account.ContractConfig{Journals: j, Native: []account.GoContract{{ID: id, Version: "1", Methods: map[string]account.GoMethod{
		"Echo": account.TypedMethod(2, func(g *account.GoContext, n uint64) (uint64, error) { return n, nil }),
		"Missing": account.TypedMethod(1, func(g *account.GoContext, n uint64) (uint64, error) {
			_, _ = account.CallAs[uint64](g, owner, "Echo", n)
			return n, nil
		}),
		"Read": account.TypedMethod(1, func(g *account.GoContext, n uint64) (uint64, error) {
			_, err := account.CallAs[assetcap.Amount](g, system.Asset.Address(), "BalanceOf", owner)
			return n, err
		}),
	}}}}}
	makeChain := func(depth int) *chain {
		cfg.Contracts.MaxCallDepth = depth
		e, err := newBoundEngine(cfg)
		if err != nil {
			t.Fatal(err)
		}
		st, err := e.Genesis(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return &chain{t: t, engine: e, state: st, key: key, sender: owner}
	}
	c := makeChain(2)
	addr := account.ContractID(id.Address())
	rs, _ := c.block(c.call(addr, 5, "Echo", uint64(7)), c.call(addr, 5, "Missing", uint64(7)), c.call(addr, 5, "Read", uint64(7)))
	var n uint64
	if rs[0].GasUsed != 2 || contract.DecodeOutput(rs[0].Output, &n) != nil || n != 7 || rs[1].Status != account.StatusRevert || rs[2].Status != account.StatusSuccess {
		t.Fatal(rs)
	}
	if err := c.engine.ValidateTransaction(t.Context(), c.call(account.ContractID(owner), 50000, "Echo", uint64(1))); err == nil {
		t.Fatal("VM target accepted")
	}
	if err := c.engine.ValidateTransaction(t.Context(), c.deployPackage([]byte("code"), 500000)); err == nil {
		t.Fatal("deployment accepted without VM")
	}
	input, err := contract.EncodeCall("Echo", uint64(42))
	if err != nil {
		t.Fatal(err)
	}
	q, err := c.engine.QueryCall(t.Context(), core.NewMapState(c.state, ""), nil, account.EncodedCall(id.Address(), input, 5))
	if err != nil || q.Status != account.StatusSuccess || contract.DecodeOutput(q.Output, &n) != nil || n != 42 {
		t.Fatal(q, err)
	}
	shallow := makeChain(1)
	if shallow.engine.Protocol().Version == c.engine.Protocol().Version {
		t.Fatal("unbound depth")
	}
	rs, _ = shallow.block(shallow.call(addr, 5, "Read", uint64(1)))
	if rs[0].Status != account.StatusRevert {
		t.Fatal(rs[0])
	}
}

// Returning from a nested call must not reset the root's used allowance.
func TestNestedCollectBudget(t *testing.T) {
	root, child := system.SystemContract(8), system.SystemContract(9)
	c := newChain(t, account.GoContract{ID: root, Version: "1", Methods: map[string]account.GoMethod{
		"Charge": {Gas: 1, Run: func(g *account.GoContext, args []string) (string, error) {
			if _, err := g.Call(system.Asset.Address(), "Collect", "60"); err != nil {
				return "", err
			}
			if _, err := g.Call(child.Address(), "Echo", args[0]); err != nil {
				return "", err
			}
			return g.Call(system.Asset.Address(), "Collect", args[0])
		}},
	}}, account.GoContract{ID: child, Version: "1", Methods: map[string]account.GoMethod{
		"Echo": {Gas: 1, Run: func(g *account.GoContext, args []string) (string, error) { return args[0], nil }},
	}})
	for _, tc := range []struct {
		second, status string
		charge         uint64
	}{{"41", account.StatusRevert, 0}, {"40", account.StatusSuccess, 100}} {
		before := c.account()
		tx := c.call(account.ContractID(root.Address()), 100, "Charge", tc.second)
		tx = resign(t, c, tx, func(x *account.Transaction) { x.Allowance = assetcap.Units(100) })
		rs, fees := c.block(tx)
		after := c.account()
		if rs[0].Status != tc.status || fees > 107 || after.Nonce != before.Nonce+1 || u64(before.Balance)-u64(after.Balance) != fees+tc.charge {
			t.Fatal(tc, rs[0], before, after)
		}
	}
}
