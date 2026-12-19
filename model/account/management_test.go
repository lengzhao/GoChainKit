package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

const (
	testCreateFee = 1000
	testPublicity = 50
)

// rootEngine is root shard 1 of a platform whose initial shards are 1, 2, 3
// (4 members each), with the management contract enabled.
func rootEngine(t *testing.T, change func(*system.Management), allocations ...assetcap.Allocation) *Engine {
	t.Helper()
	m := &system.Management{CreateFee: assetcap.Units(testCreateFee), PublicitySlots: testPublicity, Members: 4, PairMessages: 2, MaxInbound: 4000, MaxShards: 1 << 16,
		Initial: map[uint64]uint64{1: 0, 2: 0, 3: 0}, Keys: [][]byte{memberKey(1, 0)}}
	if change != nil {
		change(m)
	}
	return bound(t, Config{Network: ShardNetwork(neighborPlatform[:], 1), Allocations: allocations, Signatures: gcked.Verifier{},
		Shard: &ShardConfig{Platform: neighborPlatform[:], ID: 1, Management: m}})
}

// rootAt is the execution context of a root block at slot.
func rootAt(slot uint64) blockEnv {
	l := &shardcap.Layout{Platform: neighborPlatform, Shard: 1, Delay: 3, PairMessages: 2, Chains: shardcap.Table(make([]uint64, 3), nil)}
	return blockEnv{height: slot, block: &shardcap.Block{Layout: l, Slot: slot}}
}

func memberKey(shard uint64, i int) []byte {
	return bytes.Repeat([]byte{byte(shard*16) + byte(i) + 1}, 32)
}

func creationMembers(shard uint64, n int) []shardcap.ShardMember {
	out := make([]shardcap.ShardMember, n)
	for i := range out {
		out[i] = shardcap.ShardMember{ID: fmt.Sprintf("s%d-%d", shard, i), Key: memberKey(shard, i)}
	}
	return out
}

func createReq(parent uint64, right bool, activation uint64, nonce uint64) Transaction {
	child := parent * 2
	if right {
		child++
	}
	return Transaction{Kind: KindCall, Shard: ShardID(system.RootShard), Nonce: nonce, Fee: assetcap.Units(1), Payload: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: child, Activation: activation, Members: creationMembers(child, 4), Burn: assetcap.Units(testCreateFee)})}
}

type mgmtFixture struct {
	t     *testing.T
	e     *Engine
	key   ed25519.PrivateKey
	addr  assetcap.Address
	state map[string][]byte
	nonce uint64
}

func newMgmt(t *testing.T, change func(*system.Management)) *mgmtFixture {
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
	addr := Transaction{}.withKey(key).Sender()
	e := rootEngine(t, change, assetcap.Allocation{Address: addr, Amount: assetcap.Units(100 * testCreateFee)})
	g, err := e.Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &mgmtFixture{t: t, e: e, key: key, addr: addr, state: g}
}

// try executes raw (nonce filled in) at slot against the current state and
// commits it on success.
func (f *mgmtFixture) try(slot uint64, raw Transaction) ([]byte, error) {
	f.t.Helper()
	raw.Nonce = f.nonce + 1
	tx, err := sign(f.e, f.key, raw)
	if err != nil {
		return nil, err
	}
	tr, err := f.e.ExecuteInContext(context.Background(), modeltest.Reader(f.state), []core.Transaction{tx}, rootAt(slot))
	if err != nil {
		return nil, err
	}
	next := map[string][]byte{}
	for k, v := range f.state {
		next[k] = v
	}
	for k, v := range tr.Writes {
		next[k] = v
	}
	f.state, f.nonce = next, f.nonce+1
	return tr.Receipts[0].Data, nil
}

func (f *mgmtFixture) registrations() []shardcap.Registration {
	f.t.Helper()
	r, err := system.ReadRegistrations(context.Background(), modeltest.Reader(f.state))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// TestCreateShardRegisters: a valid request at slot 100 registers shard 6
// (left child of 3) at the earliest activation slot, burns fee and amount,
// and leaves a readable registration.
func TestCreateShardRegisters(t *testing.T) {
	f := newMgmt(t, nil)
	receipt, err := f.try(100, createReq(3, false, 100+testPublicity, 0))
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := system.CreatedShard(receipt); !ok || id != 6 {
		t.Fatalf("receipt %x", receipt)
	}
	ctx := context.Background()
	state := modeltest.Reader(f.state)
	if a, _ := ReadAccount(ctx, state, f.addr); a.Balance != assetcap.Units(100*testCreateFee-testCreateFee-1) || a.Nonce != 1 {
		t.Fatalf("requester %+v", a)
	}
	if s, _ := ReadSupply(ctx, state); s.Burned != assetcap.Units(testCreateFee+1) || s.Out != assetcap.Units(0) {
		t.Fatalf("supply %+v", s)
	}
	regs := f.registrations()
	if len(regs) != 1 || regs[0].ID != 6 || regs[0].Parent != 3 || regs[0].Activation != 150 || regs[0].Slot != 100 || regs[0].Burned != assetcap.Units(testCreateFee) ||
		regs[0].Requester != f.addr || len(regs[0].Members) != 4 || !bytes.Equal(regs[0].Members[2].Key, memberKey(6, 2)) {
		t.Fatalf("registrations %+v", regs)
	}
}

// TestCreateShardRejects covers authority, duplicates, shard zero, overflow,
// publicity, fee, members and capacity.
func TestCreateShardRejects(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*system.Management)
		req    func(*system.CreatePayload)
		want   string
	}{
		"zero parent":          {req: func(r *system.CreatePayload) { r.ID = 0 }, want: "shard 0 has no children"},
		"missing parent":       {req: func(r *system.CreatePayload) { r.ID = 10 }, want: "parent shard 5 is not active"},
		"initial duplicate":    {req: func(r *system.CreatePayload) { r.ID = 2 }, want: "already exists"},
		"root duplicate":       {req: func(r *system.CreatePayload) { r.ID = 1 }, want: "shard 0 has no children"},
		"publicity":            {req: func(r *system.CreatePayload) { r.Activation = 100 + testPublicity - 1 }, want: "publicity"},
		"publicity overflow":   {change: func(m *system.Management) { m.PublicitySlots = ^uint64(0) }, want: "publicity"},
		"low fee":              {req: func(r *system.CreatePayload) { r.Burn = assetcap.Units(testCreateFee - 1) }, want: "creation amount"},
		"member count":         {req: func(r *system.CreatePayload) { r.Members = r.Members[:3] }, want: "need 4 members"},
		"initial key":          {req: func(r *system.CreatePayload) { r.Members[1].Key = memberKey(1, 0) }, want: "already used"},
		"capacity":             {change: func(m *system.Management) { m.MaxInbound = 10 }, want: "inbound capacity"},
		"max shards":           {change: func(m *system.Management) { m.MaxShards = 3 }, want: "already has 3 shards"},
		"zero activation":      {req: func(r *system.CreatePayload) { r.Activation = 0 }, want: "activate after slot 0"},
		"duplicate member key": {req: func(r *system.CreatePayload) { r.Members[1].Key = r.Members[0].Key }, want: "unique 32-byte key"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMgmt(t, c.change)
			raw := createReq(3, false, 100+testPublicity, 0)
			if c.req != nil {
				editArgs(&raw, c.req)
			}
			_, err := f.try(100, raw)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if _, ok := disposition(err); ok && !is(err, core.TransactionRejected) {
				t.Fatalf("not rejected: %v", err)
			}
			if len(f.registrations()) != 0 {
				t.Fatal("rejected request registered a shard")
			}
		})
	}
}

// TestCreateShardBoundaries: the first allowed activation slot is exactly
// slot+publicity; a registered ID is taken while pending and after; a child
// of a pending shard waits for its activation; keys stay unique.
func TestCreateShardBoundaries(t *testing.T) {
	f := newMgmt(t, nil)
	if _, err := f.try(100, createReq(3, true, 100+testPublicity, 0)); err != nil {
		t.Fatal("boundary slot rejected:", err)
	}
	if _, err := f.try(101, createReq(3, true, 500, 0)); !errors.Is(err, system.ErrShardExists) {
		t.Fatalf("pending duplicate: %v", err)
	}
	// Shard 7 activates at 150: its child 15 can be requested from slot 150.
	if _, err := f.try(149, createReq(7, true, 1000, 0)); err == nil || !strings.Contains(err.Error(), "not active at slot 149") {
		t.Fatalf("child of a pending shard: %v", err)
	}
	reused := createReq(3, false, 1000, 0)
	editArgs(&reused, func(p *system.CreatePayload) { p.Members[3].Key = memberKey(7, 0) })
	if _, err := f.try(149, reused); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("registered key reused: %v", err)
	}
	if _, err := f.try(150, createReq(7, true, 150+testPublicity, 0)); err != nil {
		t.Fatal("child of an active registered shard:", err)
	}
	if _, err := f.try(300, createReq(7, true, 400, 0)); !errors.Is(err, system.ErrShardExists) {
		t.Fatalf("active duplicate: %v", err)
	}
	// Sparse IDs: 1, 2, 3 initial; 7 and 15 registered, 4–6 and 8–14 absent.
	regs := f.registrations()
	if len(regs) != 2 || regs[0].ID != 7 || regs[1].ID != 15 || regs[1].Parent != 7 {
		t.Fatalf("registrations %+v", regs)
	}
}

// TestCreateShardAuthority: only the root executes creations. A request
// signed for another shard is invalid there; one signed for the root is
// misdirected anywhere else; plain chains reject the kind.
func TestCreateShardAuthority(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
	addr := Transaction{}.withKey(key).Sender()
	child, env := neighborEngine(t, 3, 100, nil, assetcap.Allocation{Address: addr, Amount: assetcap.Units(100 * testCreateFee)})
	raw := createReq(3, false, 200, 1)
	raw.Shard = ShardID(3)
	tx, err := sign(child, key, raw)
	if err != nil {
		t.Fatal(err)
	}
	var wrong *WrongShardError
	if _, err = child.ExecuteInContext(ctx, genesisOf(t, child), []core.Transaction{tx}, env); err == nil || errors.As(err, &wrong) || !strings.Contains(err.Error(), "only the root shard") {
		t.Fatalf("non-root creation: %v", err)
	}
	raw.Shard = ShardID(system.RootShard)
	tx, _ = sign(child, key, raw)
	if err = child.ValidateTransaction(ctx, tx); !errors.As(err, &wrong) || wrong.Expected != system.RootShard {
		t.Fatalf("root request on shard 3: %v", err)
	}
	// A root without management configuration cannot create either.
	bare := bound(t, Config{Network: ShardNetwork(neighborPlatform[:], 1), Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: neighborPlatform[:], ID: 1}})
	tx, _ = sign(bare, key, raw)
	if err = bare.ValidateTransaction(ctx, tx); err == nil || !strings.Contains(err.Error(), "no management contract") {
		t.Fatalf("bare root: %v", err)
	}
	plain := testEngine(t, "plain")
	raw.Shard = nil
	tx, _ = sign(plain, key, raw)
	if err = plain.ValidateTransaction(ctx, tx); err == nil {
		t.Fatal("plain chain accepted a shard creation")
	}
	if _, err = New(Config{Network: ShardNetwork(neighborPlatform[:], 2), Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: neighborPlatform[:], ID: 2, Management: &system.Management{}}}); err == nil {
		t.Fatal("management contract outside the root")
	}
	// Shape: payload only on its kind; no recipient.
	for name, r := range map[string]Transaction{
		"payload on transfer": {Kind: KindTransfer, Shard: ShardID(1), Nonce: 1, Payload: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: 5})},
		"missing payload":     {Kind: KindCall, Shard: ShardID(1), Nonce: 1, Payload: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: 0, Burn: assetcap.Units(5)})},
		"recipient":           {Kind: KindCall, Shard: ShardID(1), Nonce: 1, Payload: system.ShardManager.MustCall("CreateShard", map[string]int{"To": 1})},
	} {
		r.PublicKey = key.Public().(ed25519.PublicKey)
		if _, err := r.SigningPayload(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestCreateShardChildIDs: right child of 2^63−1 is 2^64−1; depth-63 shards
// (ID ≥ 2^63) have no representable children.
func TestCreateShardChildIDs(t *testing.T) {
	if id, err := (system.CreateShard{Parent: 1<<63 - 1, Right: true}).Child(); err != nil || id != ^uint64(0) {
		t.Fatalf("right child of 2^63-1: %d %v", id, err)
	}
	if id, err := (system.CreateShard{Parent: 1<<63 - 1}).Child(); err != nil || id != 1<<64-2 {
		t.Fatalf("left child of 2^63-1: %d %v", id, err)
	}
	for _, p := range []uint64{1 << 63, ^uint64(0)} {
		for _, right := range []bool{false, true} {
			if _, err := (system.CreateShard{Parent: p, Right: right}).Child(); err == nil {
				t.Fatalf("child of depth-63 shard %d", p)
			}
		}
	}
}

// TestManagementBindsRootGenesis: management rules are part of the root's
// consensus identity.
func TestManagementBindsRootGenesis(t *testing.T) {
	a := rootEngine(t, nil).Protocol().Version
	if b := rootEngine(t, func(m *system.Management) { m.CreateFee, _ = m.CreateFee.Add(assetcap.Units(1)) }).Protocol().Version; a == b {
		t.Fatal("create fee outside the binding")
	}
	if b := rootEngine(t, nil).Protocol().Version; a != b {
		t.Fatal("binding not deterministic")
	}
}

// TestCreateShardAdmission: the pool rejects creations the next block could
// not execute.
func TestCreateShardAdmission(t *testing.T) {
	f := newMgmt(t, nil)
	raw := createReq(3, false, 100+testPublicity-1, 1)
	tx, err := sign(f.e, f.key, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.e.CheckAdmission(context.Background(), modeltest.Reader(f.state), tx, rootAt(100)); !is(err, core.TransactionRejected) || !strings.Contains(err.Error(), "publicity") {
		t.Fatalf("admission: %v", err)
	}
	editArgs(&raw, func(p *system.CreatePayload) { p.Activation++ })
	tx, _ = sign(f.e, f.key, raw)
	if _, err = f.e.CheckAdmission(context.Background(), modeltest.Reader(f.state), tx, rootAt(100)); err != nil {
		t.Fatal(err)
	}
}

func TestParentOverflowBeforeEncoding(t *testing.T) {
	for _, parent := range []uint64{1 << 63, ^uint64(0)} {
		if _, err := (system.CreateShard{Parent: parent, Right: true}).Child(); err == nil {
			t.Fatal("accepted overflowing parent")
		}
	}
}
