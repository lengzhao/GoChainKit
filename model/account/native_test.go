package account

import (
	"context"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

func TestNativeManagementAndGovernance(t *testing.T) {
	ctx := context.Background()
	off := newMgmt(t, nil)
	f := newMgmt(t, func(m *system.Management) { m.Governor = off.addr })
	read := func(c system.SystemContract, method string, id uint64) any {
		t.Helper()
		v, err := f.e.ReadSystem(ctx, modeltest.Reader(f.state), c.Address(), method, id)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if read(system.ShardManager, "GetShard", 2).(system.ShardInfo).Parent != 1 {
		t.Fatal("genesis topology")
	}
	initial := f.state
	fee := asset.Units(testCreateFee + 1)
	p, err := system.Governance.Call("SetCreateFee", system.SetCreateFeeArgs{CreateFee: fee})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := NewCall(ShardID(1), 1, asset.Units(2), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = off.try(1, tx); err == nil {
		t.Fatal("governance enabled by default")
	}
	other := newMgmt(t, func(m *system.Management) { m.Governor = asset.Address{1} })
	if _, err = other.try(1, tx); err == nil {
		t.Fatal("unauthorized fee update")
	}
	if _, err = f.try(1, tx); err != nil {
		t.Fatal(err)
	}
	if read(system.Governance, "GetParameters", 0).(system.GovernanceParameters).CreateFee != fee {
		t.Fatal("governance change lost")
	}
	v, err := f.e.ReadSystem(ctx, modeltest.Reader(initial), system.ShardManager.Address(), "GetCreateFee", 0)
	if err != nil || v != asset.Units(testCreateFee) {
		t.Fatalf("historical state %v %v", v, err)
	}
	req := createReq(2, true, 2)
	if _, err = f.try(2, req); err == nil {
		t.Fatal("accepted old fee")
	}
	editArgs(&req, func(p *system.CreatePayload) { p.Burn = fee })
	if _, err = f.try(2, req); err != nil {
		t.Fatal(err)
	}
	if read(system.ShardManager, "GetShard", 5) != (system.ShardInfo{ID: 5, Parent: 2, Activation: 55}) || len(read(system.ShardManager, "ListShards", 0).([]system.ShardInfo)) != 4 {
		t.Fatal("registration lost")
	}
}

func TestNativeWireAndReservedAddresses(t *testing.T) {
	f := newMgmt(t, nil)
	raw := createReq(2, true, 1)
	tx, err := sign(f.e, f.key, raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := f.e.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	var w wire
	var args system.CreatePayload
	if wirecodec.Unmarshal(data, &w) != nil || w.Contract != system.ShardManager.Address() || w.Method != "CreateShard" || wirecodec.Unmarshal(w.Args, &args) != nil || args.ID != 5 {
		t.Fatalf("invalid call %s", data)
	}
	// A caller cannot reintroduce an activation override in the wire payload.
	legacy, err := wirecodec.Marshal(struct {
		ID, Activation uint64
		Members        []shard.ShardMember
		Burn           asset.Amount
	}{ID: args.ID, Activation: 1000, Burn: args.Burn})
	if err != nil {
		t.Fatal(err)
	}
	badCall := raw.withKey(f.key)
	badCall.Args = legacy
	if _, err = badCall.SigningPayload(); err == nil {
		t.Fatal("accepted caller-specified activation")
	}
	got, err := f.e.DecodeTransaction(data)
	if err != nil || got.ID() != tx.ID() {
		t.Fatalf("decode %v", err)
	}
	for _, k := range []uint8{3, 4, 5, 6, 7, 8, 9, 11, 12, 13, 14, 15, 16, 255} {
		w.Version = k
		bad, _ := wirecodec.Marshal(w)
		var v Transaction
		if wirecodec.Unmarshal(bad, &v) == nil {
			t.Fatalf("accepted kind %d", k)
		}
	}
	for _, bad := range []Call{
		{Contract: system.Treasury.Address(), Args: []byte(`{"Method":"ClaimTransfer","Args":{}}`)},
		{Contract: system.Election.Address(), Method: "CreateShard", Args: w.Args},
		{Contract: system.ShardManager.Address(), Method: "createShard", Args: w.Args, GasLimit: 1},
		{Contract: system.ShardManager.Address(), Args: []byte(`{"Method":"CreateShard","Args":{"ID":5,"unknown":1}}`)},
		{Contract: system.Governance.Address(), Args: []byte(`{"Method":"Unknown","Args":{}}`)},
	} {
		if _, err := NewCall(ShardID(1), 1, raw.MaxFee, bad); err == nil {
			t.Fatal("accepted malformed call")
		}
	}
}

func TestNativeQueryAndSignedCall(t *testing.T) {
	f := newMgmt(t, nil)
	call := system.ShardManager.MustCall("GetShard", uint64(2))
	r, err := f.e.QueryCall(t.Context(), modeltest.Reader(f.state), rootAt(1), call)
	if err != nil || r.Status != StatusSuccess || !r.Fee.IsZero() {
		t.Fatal(r, err)
	}
	data, err := f.try(1, Transaction{Call: call, MaxFee: asset.Units(call.GasLimit)})
	if err != nil {
		t.Fatal(err)
	}
	paid, err := DecodeReceipt(data)
	if err != nil || paid.Status != StatusSuccess || paid.Fee != asset.Units(r.GasUsed) || string(paid.Output) != string(r.Output) {
		t.Fatal(paid, err)
	}
}

func TestSystemTraversalGas(t *testing.T) {
	f := newMgmt(t, nil)
	call := system.ShardManager.MustCall("ListShards", nil)
	for _, tc := range []struct {
		limit  uint64
		status string
		used   uint64
	}{{5, StatusOutOfGas, 5}, {6, StatusSuccess, 6}, {20, StatusSuccess, 6}} {
		call.GasLimit = tc.limit
		r, err := f.e.QueryCall(t.Context(), modeltest.Reader(f.state), rootAt(1), call)
		if err != nil || r.Status != tc.status || r.GasUsed != tc.used || !r.Fee.IsZero() {
			t.Fatal(tc, r, err)
		}
		raw, err := f.try(f.nonce+1, Transaction{Call: call, MaxFee: asset.Units(tc.limit)})
		if err != nil {
			t.Fatal(err)
		}
		paid, err := DecodeReceipt(raw)
		if err != nil || paid.GasUsed != tc.used || paid.Status != tc.status || paid.Fee != asset.Units(tc.used) || paid.Refund != asset.Units(tc.limit-tc.used) {
			t.Fatal(tc, paid, err)
		}
	}
}
