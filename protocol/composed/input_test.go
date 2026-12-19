package composed

import (
	"bytes"
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type inputSource struct {
	shard.ReferenceSource
	reads int
	data  []byte
}

func (s *inputSource) List(context.Context, uint64, core.ID) ([][]byte, error) {
	s.reads++
	if s.data == nil {
		return nil, shard.ErrUnavailable
	}
	return [][]byte{s.data}, nil
}
func TestPreparedNeighborInput(t *testing.T) {
	l := &shard.Layout{Shard: 2, Platform: [32]byte{1}, Delay: 2, PairMessages: 2, Chains: map[uint64]shard.Chain{1: {}, 2: {}}}
	src := new(inputSource)
	p := &Protocol{cfg: Config{Shard: l, References: src}}
	h := Header{Height: 3}
	h.NeighborRefs[shard.Parent] = [32]byte{2}
	ctx := context.Background()
	if _, err := p.shardBlock(ctx, h); err == nil {
		t.Fatal("missing input accepted")
	}
	m := shard.Envelope{Version: shard.EnvelopeVersion, Origin: 1, Dst: 2, NextHop: 2, Platform: l.Platform, OriginTx: [32]byte{3}, Payload: shard.Call{From: [32]byte{1}, Contract: [32]byte{2}, Gas: 9, Input: []byte{7}}.Encode()}
	src.data = m.Encode()
	read := func(want int) *shard.Block {
		t.Helper()
		b, err := p.shardBlock(ctx, h)
		if err != nil || src.reads != want {
			t.Fatalf("reads %d want %d: %v", src.reads, want, err)
		}
		_, c := b.Inputs[0].Unpack()
		if err != nil || !bytes.Equal(c.Input, []byte{7}) || b.Faults[1] != 0 || b.View != h.View {
			t.Fatal("shared mutable input", err)
		}
		c.Input[0] = 0
		return b
	}
	b := read(2)
	b.Inputs[0] = shard.PreparedMessage{}
	b.Faults[1] = 10
	h.View++
	if read(2).Inputs[0].ID() != m.ID() {
		t.Fatal("payload escaped")
	}
	h.NeighborRefs[shard.Parent][0]++
	read(3)
	l.Chains[3] = shard.Chain{Activation: 10}
	read(4)
	h.Height++
	read(5)
}
