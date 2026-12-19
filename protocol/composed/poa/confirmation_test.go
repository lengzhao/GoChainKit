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
	gen := composed.Envelope{Header: composed.Header{Version: composed.ShardHeaderVersion, Binding: make([]byte, 32)}}
	chain[gen.ID()] = gen
	child := func(b composed.Envelope, set byte, empty bool) composed.Envelope {
		h := b.Header.Height + 1
		committee := make([]byte, 34)
		committee[1] = 4
		committee[2] = set
		v := composed.Envelope{Header: composed.Header{Version: composed.ShardHeaderVersion, Height: h, Parent: []byte(b.ID()), Binding: gen.Header.Binding, Consensus: committee}}
		if !empty {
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
	// Slots 2-4 are empty, so slot 5 repeats slot 1's signer.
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
		h, id, ok := choice.CachedConfirmation(tip.ID())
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
