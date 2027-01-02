package system

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
)

func TestRegistrationNotice(t *testing.T) {
	ctx := context.Background()
	m := &Management{BatchBFTHandoff: true, CheckpointSlots: 24, Initial: map[uint64]uint64{1: 0}, PublicitySlots: 24, Members: 21, PairMessages: 1, MaxInbound: 100, MaxShards: 10}
	e := New(&ShardConfig{ID: 1, Management: m}, nil)
	raw, err := wirecodec.Marshal(shard.Registration{ID: 2, Parent: 1, Slot: 100, Activation: 180})
	if err != nil {
		t.Fatal(err)
	}
	st := lockStore{registryKey(2): raw, topologyKey: encodeTopology(map[uint64]uint64{2: 180})}
	g := scopedStore{getFunc: func(_ context.Context, key string) ([]byte, bool, error) { v, ok := st[key]; return v, ok, nil }, fee: func(context.Context) (asset.Amount, error) { return asset.Units(1), nil }}
	m.PublicitySlots = 23
	if err := e.checkCreate(ctx, g, asset.Units(1), &CreateShard{Parent: 2}, &shard.Block{Slot: 124, Layout: &shard.Layout{Shard: 1, Delay: 60}}); err == nil {
		t.Fatal("accepted P=23")
	}
	m.PublicitySlots = 24
	for _, tc := range []struct{ r, want uint64 }{{123, 0}, {124, 360}, {150, 360}, {300, 384}} {
		c := CreateShard{Parent: 2}
		err := e.checkCreate(ctx, g, asset.Units(1), &c, &shard.Block{Slot: tc.r, Layout: &shard.Layout{Shard: 1, Delay: 60}})
		if (err != nil) != (tc.want == 0) || err == nil && c.activation != tc.want {
			t.Fatalf("%+v: G=%d err=%v", tc, c.activation, err)
		}
	}
}
