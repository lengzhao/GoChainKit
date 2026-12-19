package account

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/model/system"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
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
	tx, err := NewCall(ShardID(1), 1, asset.Units(1), p)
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
	req := createReq(2, true, 100, 2)
	if _, err = f.try(2, req); err == nil {
		t.Fatal("accepted old fee")
	}
	editArgs(&req, func(p *system.CreatePayload) { p.Burn = fee })
	if _, err = f.try(2, req); err != nil {
		t.Fatal(err)
	}
	if read(system.ShardManager, "GetShard", 5) != (system.ShardInfo{ID: 5, Parent: 2, Activation: 100}) || len(read(system.ShardManager, "ListShards", 0).([]system.ShardInfo)) != 4 {
		t.Fatal("registration lost")
	}
}

func TestNativeWireAndReservedAddresses(t *testing.T) {
	f := newMgmt(t, nil)
	raw := createReq(2, true, 100, 1)
	tx, err := sign(f.e, f.key, raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := f.e.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Version, Kind        uint8
		Shard                *uint64
		Nonce                uint64
		Fee                  asset.Amount
		Payload              []byte
		PublicKey, Signature []byte
	}
	var call CallPayload
	var in system.NativeInput
	var args system.CreatePayload
	if wirecodec.Unmarshal(data, &w) != nil || w.Kind != KindCall || wirecodec.Unmarshal(w.Payload, &call) != nil || call.Contract != system.ShardManager.Address() || wirecodec.Unmarshal(call.Input, &in) != nil || in.Method != "CreateShard" || wirecodec.Unmarshal(in.Args, &args) != nil || args.ID != 5 {
		t.Fatalf("invalid call %s", data)
	}
	got, err := f.e.DecodeTransaction(data)
	if err != nil || got.ID() != tx.ID() {
		t.Fatalf("decode %v", err)
	}
	for _, k := range []uint8{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 255} {
		w.Kind = k
		bad, _ := wirecodec.Marshal(w)
		var v Transaction
		if wirecodec.Unmarshal(bad, &v) == nil {
			t.Fatalf("accepted kind %d", k)
		}
	}
	for _, bad := range []CallPayload{
		{Contract: system.Treasury.Address(), Input: []byte(`{"Method":"ClaimTransfer","Args":{}}`)},
		{Contract: system.Election.Address(), Input: call.Input},
		{Contract: system.ShardManager.Address(), Input: call.Input, GasLimit: 1},
		{Contract: system.ShardManager.Address(), Input: []byte(`{"Method":"CreateShard","Args":{"ID":5,"unknown":1}}`)},
		{Contract: system.Governance.Address(), Input: []byte(`{"Method":"Unknown","Args":{}}`)},
	} {
		if _, err := NewCall(ShardID(1), 1, raw.Fee, bad); err == nil {
			t.Fatal("accepted malformed call")
		}
	}
}
