package system

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"

	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
)

func TestInstallInheritedRosterOnce(t *testing.T) {
	ctx := context.Background()
	e := New(&ShardConfig{ID: 3}, nil)
	st := lockStore{}
	b := &shard.Block{Layout: &shard.Layout{Shard: 3, Delay: 2, Chains: map[uint64]shard.Chain{1: {}, 3: {Activation: 50}}}, Slot: 51}
	if err := e.BeginBlock(ctx, st, b); err == nil {
		t.Fatal("normal startup block accepted")
	}
	b.Placeholder = true
	for b.Slot = 51; b.Slot < 54; b.Slot++ {
		if err := e.BeginBlock(ctx, st, b); err != nil || len(st) != 0 {
			t.Fatalf("early roster/duty: %v %v", err, st)
		}
	}
	ms := []validator.Member{{ID: "new-parent-leader", Key: signer.PublicKey{Algorithm: "ed25519", Bytes: bytes.Repeat([]byte{42}, 32)}}}
	snapshot := shard.AppendMembers(nil, ms)
	for _, bad := range [][]byte{nil, snapshot[:2], append(bytes.Clone(snapshot), 1)} {
		b.ParentSnapshot = bad
		if err := e.BeginBlock(ctx, st, b); err == nil || len(st) != 0 {
			t.Fatal("accepted invalid snapshot")
		}
	}
	b.ParentSnapshot = snapshot
	if err := e.BeginBlock(ctx, st, b); err != nil {
		t.Fatal(err)
	}
	b.Placeholder = false
	b.Slot++
	b.ParentSnapshot = nil
	if err := e.BeginBlock(ctx, st, b); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(st[shard.MembersKey], shard.EncodeActive(0, ms)) || len(st) != 1 {
		t.Fatalf("inherited state %v", st)
	}
}

func TestLaunchBindsRegistrationAndEveryUpstreamBlock(t *testing.T) {
	ctx := context.Background()
	l := &shard.Layout{Shard: 1, Delay: 3, Chains: map[uint64]shard.Chain{1: {}, 3: {}, 7: {}, 15: {Activation: 80}}}
	b := &shard.Block{Layout: l, Slot: 74, Placeholder: true}
	e := New(&ShardConfig{ID: 1, Management: &Management{PublicitySlots: 50}}, nil)
	st := vaultTestStore{lockStore: lockStore{}}
	key := "shard/launch/" + string(binary.BigEndian.AppendUint64(nil, 15))
	tx := bytes.Repeat([]byte{9}, 32)
	for _, slot := range []uint64{25, 24} {
		raw, err := wirecodec.Marshal(shard.Registration{ID: 15, Parent: 7, Slot: slot, Activation: 80, Tx: tx})
		if err != nil {
			t.Fatal(err)
		}
		st.lockStore[registryKey(15)] = raw
		err = e.BeginBlock(ctx, st, b)
		if slot == 25 {
			if err == nil || st.lockStore[key] != nil {
				t.Fatal("premature launch")
			}
		} else if err != nil || !bytes.Equal(st.lockStore[key], append(binary.BigEndian.AppendUint64(nil, 80), tx...)) {
			t.Fatalf("root launch: %v", err)
		}
	}
	for _, id := range []uint64{3, 7} {
		l.Shard = id
		b.Slot += l.Delay
		b.ParentRef = ""
		e = New(&ShardConfig{ID: id}, nil)
		st.lockStore = lockStore{}
		if err := e.BeginBlock(ctx, st, b); !errors.Is(err, shard.ErrUnavailable) || len(st.lockStore) != 0 {
			t.Fatalf("missing upstream on %d: %v", id, err)
		}
		ref := bytes.Repeat([]byte{byte(id)}, 32)
		b.ParentRef = core.ID(ref)
		if err := e.BeginBlock(ctx, st, b); err != nil || !bytes.Equal(st.lockStore[key], append(binary.BigEndian.AppendUint64(nil, 80), ref...)) {
			t.Fatalf("relay on %d: %v", id, err)
		}
	}
}
