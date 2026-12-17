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
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"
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
	p, err := contract.Compile(context.Background(), source, dir)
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

func newEngine(t *testing.T, gas account.GasSchedule) *account.Engine {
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
		Contracts: &account.ContractConfig{Runtime: rt, Journals: journals, Gas: gas}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newChain(t *testing.T) *chain {
	t.Helper()
	e := newEngine(t, account.GasSchedule{})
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
	return c.sign(account.Transaction{Kind: account.KindDeploy, Code: code, GasLimit: limit, Fee: assetcap.Units(limit)})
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
	// Fee above GasLimit*GasPrice: the surplus is refunded with unused gas.
	return c.sign(account.Transaction{Kind: account.KindCall, To: to, Input: in, GasLimit: limit, Fee: assetcap.Units(limit + 7)})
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
		if bytes.Equal(r.Data, account.TransferReceipt) {
			rs = append(rs, nil)
			continue
		}
		d, err := account.DecodeReceipt(r.Data)
		if err != nil {
			t.Fatal(err)
		}
		rs = append(rs, &d)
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
		c.call(address, 1_000_000, "Fail", int64(99)),                                                // revert
		c.call(address, 200_000, "Burn"),                                                             // runtime out of gas
		c.call(address, 2_000_000, "Nested", string(peer)),                                           // nested failure
		c.call(address, 21_000, "Count"),                                                             // intrinsic out of gas
		c.call(account.ContractID(assetcap.Address{1}), 1_000_000, "Count"),                          // not deployed
		c.call(address, 1_000_000, "Missing"),                                                        // unknown function
		c.sign(account.Transaction{To: c.sender, Amount: assetcap.Units(1), Fee: assetcap.Units(2)}), // transfer in between
	}
	rs, blockFee := c.block(txs...)
	want := []string{account.StatusRevert, account.StatusOutOfGas, account.StatusRevert, account.StatusOutOfGas, account.StatusRevert, account.StatusRevert}
	for i, status := range want {
		r := rs[i]
		if r.Status != status || len(r.Events) != 0 || r.Output != nil || r.Contract != "" {
			t.Fatalf("tx %d: %+v, want %s", i, r, status)
		}
		if status == account.StatusOutOfGas && r.Refund != assetcap.Units(7) { // only the fee surplus above the limit
			t.Fatalf("tx %d: out of gas must use the whole limit: %+v", i, r)
		}
		if r.Fee == assetcap.Units(0) {
			t.Fatalf("tx %d: failure must still pay gas", i)
		}
	}
	if rs[6] != nil {
		t.Fatal("transfer receipt changed")
	}
	spent := checkFees(t, rs[:6], blockFee-2) + 2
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
		c.sign(account.Transaction{Kind: account.KindDeploy, Code: garbage, GasLimit: 1_000_000, Fee: assetcap.Units(1_000_000)}),
		c.sign(account.Transaction{Kind: account.KindDeploy, Code: bad, GasLimit: 15_000_000, Fee: assetcap.Units(15_000_000)}),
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

	// Reservation above balance, nonce gap and block gas are deferred.
	rich := c.call(address, 20_000_000, "Count")
	rich = resign(t, c, rich, func(tx *account.Transaction) { tx.Fee = assetcap.Units(funds * 2) })
	if _, err := execute(t, c.engine, c.state, 9, rich); disposition(err) != core.TransactionDeferred {
		t.Fatalf("unaffordable gas: %v", err)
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
	if adm, err := c.engine.CheckAdmission(ctx, core.NewMapState(c.state, ""), rich, nil); err != nil || !adm.Deferred {
		t.Fatalf("admission of unaffordable gas: %+v %v", adm, err)
	}

	// Malformed contract transactions are invalid before execution.
	in, _ := contract.EncodeCall("Count")
	to, _ := account.ContractAddress(address)
	for name, tx := range map[string]account.Transaction{
		"amount":       {Kind: account.KindCall, To: to, Input: in, GasLimit: 1, Fee: assetcap.Units(1), Amount: assetcap.Units(1)},
		"no fee":       {Kind: account.KindCall, To: to, Input: in, GasLimit: 1},
		"no gas":       {Kind: account.KindCall, To: to, Input: in, Fee: assetcap.Units(1)},
		"both":         {Kind: account.KindDeploy, Code: []byte{1}, Input: in, GasLimit: 1, Fee: assetcap.Units(1)},
		"call no to":   {Kind: account.KindCall, Input: in, GasLimit: 1, Fee: assetcap.Units(1)},
		"deploy to":    {Kind: account.KindDeploy, To: to, Code: []byte{1}, GasLimit: 1, Fee: assetcap.Units(1)},
		"transfer gas": {To: c.sender, Amount: assetcap.Units(1), GasLimit: 1},
		"call code":    {Kind: account.KindCall, To: to, Input: in, Code: []byte{1}, GasLimit: 1, Fee: assetcap.Units(1)},
		"bad kind":     {Kind: 9, To: to, Input: in, GasLimit: 1, Fee: assetcap.Units(1)},
	} {
		tx.Nonce = 9
		if err := tx.Sign(context.Background(), gcked.Key(c.key), c.engine.Chain()); err == nil {
			t.Fatalf("%s: signed", name)
		}
	}
	max := account.DefaultGasSchedule.MaxGas
	for name, tx := range map[string]account.Transaction{
		"above max gas":   {Kind: account.KindCall, To: to, Input: in, GasLimit: max + 1, Fee: assetcap.Units(max + 1)},
		"fee below limit": {Kind: account.KindCall, To: to, Input: in, GasLimit: 1000, Fee: assetcap.Units(999)},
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
	tx := c.sign(account.Transaction{To: assetcap.Address{1}, Amount: assetcap.Units(5), Fee: assetcap.Units(1)})
	v, _ := account.Unwrap(tx)
	data, _ := json.Marshal(v)
	for _, field := range []string{"Code", "Input", "GasLimit"} {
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
	transfer := c.sign(account.Transaction{To: c.sender, Amount: assetcap.Units(1)})
	data, _ = c.engine.EncodeTransaction(transfer)
	padded := bytes.Replace(data, []byte(`"Fee":"0",`), []byte(`"Fee":"0","GasLimit":0,`), 1)
	if _, err := c.engine.DecodeTransaction(padded); err == nil {
		t.Fatal("non-canonical transfer accepted")
	}

	// The gas schedule and runtime identity are part of the model binding.
	plain, _ := newBoundEngine(account.Config{Network: network})
	other := newEngine(t, account.GasSchedule{CallGas: 30_000})
	versions := map[string]bool{plain.Protocol().Version: true, c.engine.Protocol().Version: true, other.Protocol().Version: true}
	if len(versions) != 3 || plain.Protocol().Version != "3" {
		t.Fatalf("versions %v", versions)
	}
}

type rejectSources struct{}

func (rejectSources) VerifySource(context.Context, uint64, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, context.Canceled
}

// On a sharded chain (protocol.md D4–D8) contract transactions execute on
// their signed Shard, since addresses imply no shard.
// Contract fees are burned into the shard supply audit like transfer fees.
func TestShardedContractRouting(t *testing.T) {
	ctx := context.Background()
	platform := bytes.Repeat([]byte{4}, 32)
	const count = 2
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
		Shard: &account.ShardConfig{Platform: platform, ID: 1}, Verifier: rejectSources{},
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
	misdeclared := sign(account.Transaction{Kind: account.KindDeploy, Shard: account.ShardID(2), Nonce: 1, Code: code, GasLimit: 11_000_000, Fee: assetcap.Units(11_000_000)})
	var wrong *account.WrongShardError
	if err := e.ValidateTransaction(ctx, misdeclared); !errors.As(err, &wrong) || wrong.Expected != 2 {
		t.Fatalf("deploy for another shard: %v", err)
	}
	peer, _ := account.CompressCode(peerPackage(t))
	for i, code := range [][]byte{code, peer} {
		tx := sign(account.Transaction{Kind: account.KindDeploy, Shard: account.ShardID(1), Nonce: uint64(i + 1), Code: code, GasLimit: 11_000_000, Fee: assetcap.Units(11_000_000)})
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
	call := account.Transaction{Kind: account.KindCall, Shard: account.ShardID(1), DstShard: account.ShardID(2), Nonce: 3, To: sender, Input: in, GasLimit: 1_000_000, Fee: assetcap.Units(1_000_000)}
	if err := call.Sign(ctx, gcked.Key(key), e.Chain()); err == nil {
		t.Fatal("signed a call with a destination shard")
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
