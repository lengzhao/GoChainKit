package main

import (
	"testing"

	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
)

// After a timeout certificate moves height h to view 1, the following
// blocks keep view 1 without a certificate: only the certificate block is a
// fill, and every block is checked against the view-1 proposer.
func TestRotationCountsOnlyCertificateBlocksAsFills(t *testing.T) {
	members := make([]shard.Member, 7)
	for i := range members {
		members[i].ID = string(rune('a' + i))
	}
	proposer := func(h, v uint64) string { return members[poa.Proposer(h, v, len(members))].ID }
	blocks := []header{
		{Height: 10, View: 0, Producer: proposer(10, 0)},
		{Height: 11, View: 1, Fill: true, Producer: proposer(11, 1)}, // fill after a timeout
		{Height: 12, View: 1, Producer: proposer(12, 1)},             // normal block, inherited view
		{Height: 13, View: 1, Producer: proposer(13, 1)},
		{Height: 14, View: 1, Producer: proposer(14, 0)}, // signed by the view-0 proposer: wrong
	}
	fills, wrong := 0, 0
	for _, b := range blocks {
		_, ok, fill := rotation(members, b)
		if fill {
			fills++
		}
		if !ok {
			wrong++
		}
	}
	if fills != 1 || wrong != 1 {
		t.Fatalf("fills %d wrong %d, want 1 and 1", fills, wrong)
	}
}
