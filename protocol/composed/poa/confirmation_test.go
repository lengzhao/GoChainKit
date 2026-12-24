package poa

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func TestIncrementalConfirmation(t *testing.T) {
	ctx := context.Background()
	chain := map[core.ID]composed.Envelope{}
	gen := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Binding: make([]byte, 32)}}
	chain[gen.ID()] = gen
	child := func(b composed.Envelope, set byte, placeholder bool) composed.Envelope {
		h := b.Header.Height + 1
		committee := make([]byte, 34)
		committee[1] = 4
		committee[2] = set
		v := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Height: h, Parent: []byte(b.ID()), Binding: gen.Header.Binding, Consensus: committee}}
		if !placeholder {
			v.Header.Producer = binary.BigEndian.AppendUint16(nil, uint16(Proposer(h, 0, 4)))
			v.Proof = []byte{1}
		}
		chain[v.ID()] = v
		return v
	}
	var inc Confirmations
	var choice Choice
	reads := 0
	load := func(id core.ID) (composed.Envelope, error) { reads++; return chain[id], nil }
	tip := gen
	var fork composed.Envelope
	// Slots 2-4 contain placeholders, so slot 5 repeats slot 1's signer.
	for i, want := range []uint64{0, 0, 0, 0, 0, 0, 0, 4, 5, 5, 5, 8} {
		if i != 0 {
			set := byte(1)
			if i >= 9 {
				set = 2
			}
			tip = child(tip, set, i >= 2 && i <= 4)
		}
		if i == 6 {
			fork = tip
		}
		before := reads
		cp, err := inc.Update(ctx, tip, load)
		if err != nil || cp.Height != want || reads != before {
			t.Fatalf("slot %d progress %d want %d reads %d: %v", i, cp.Height, want, reads-before, err)
		}
		choice.confirmations.observe(tip)
		h, id, ok := choice.cachedConfirmation(tip.ID())
		if !ok || h != want || id != core.ID(cp.ID) {
			t.Fatalf("import progress at %d: %d %v", i, h, ok)
		}
		cold, err := Confirmed(ctx, tip, load)
		if err != nil || !cold.equal(cp) {
			t.Fatalf("cold replay at %d: %v %v", i, cold, err)
		}
	}
	fork = child(fork, 1, true)
	if _, err := inc.Update(ctx, fork, func(core.ID) (composed.Envelope, error) { return composed.Envelope{}, core.ErrNotFound }); err == nil {
		t.Fatal("missing history accepted")
	}
	before := reads
	if cp, err := inc.Update(ctx, tip, load); err != nil || cp.Height != 8 || reads != before {
		t.Fatal("interrupted read changed cache")
	}
	if cp, err := inc.Update(ctx, fork, load); err != nil || cp.Height != 0 || core.ID(cp.ID) != gen.ID() {
		t.Fatal("stale branch progress", cp, err)
	}
	if cp, err := inc.Update(ctx, child(fork, 1, false), load); err != nil || cp.Height != 4 {
		t.Fatal(cp, err)
	}
}

type confirmationStore struct {
	core.ChainStore
	blocks map[core.ID]composed.Envelope
	reads  int
}

func (s *confirmationStore) Block(_ context.Context, id core.ID) (core.Block, error) {
	s.reads++
	env, ok := s.blocks[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	return composed.Wrap(env)
}

func TestChoiceConfirmationReader(t *testing.T) {
	ctx := context.Background()
	gen := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Binding: make([]byte, 32)}}
	plain := gen
	plain.Header.Type = composed.GenericBlockType
	store := &confirmationStore{blocks: map[core.ID]composed.Envelope{gen.ID(): gen, plain.ID(): plain}}
	var c Choice
	read, err := c.NewConfirmationReader(store)
	if err != nil {
		t.Fatal(err)
	}
	if h, id, err := read(ctx, gen.ID()); err != nil || h != 0 || id != gen.ID() {
		t.Fatal(h, id, err)
	}
	c.confirmations.observe(gen)
	before := store.reads
	if _, id, err := read(ctx, gen.ID()); err != nil || id != gen.ID() || before != store.reads {
		t.Fatal("cache miss", id, err)
	}
	if _, _, err := read(ctx, plain.ID()); err == nil {
		t.Fatal("accepted ordinary header")
	}
	if _, _, err := read(ctx, "missing"); err != core.ErrNotFound {
		t.Fatal(err)
	}
}
