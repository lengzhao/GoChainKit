package system

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

func TestChildFirstElection(t *testing.T) {
	ctx := t.Context()
	roster := func(offset byte) []validator.Member {
		ms := make([]validator.Member, 21)
		for i := range ms {
			n := offset + byte(i)
			ms[i] = validator.Member{ID: core.ID(fmt.Sprintf("id%d", n)), Key: signer.PublicKey{Algorithm: "ed25519", Bytes: bytes.Repeat([]byte{n}, 32)}}
		}
		return ms
	}
	inherited, next := roster(1), roster(51)
	for _, seed := range []bool{false, true} {
		t.Run(fmt.Sprintf("seeded=%t", seed), func(t *testing.T) {
			e := New(&ShardConfig{ID: 2, Election: &ElectionConfig{TermSlots: 240, Seats: 21, MinSelfStake: asset.Units(1)}}, nil)
			st := vaultTestStore{lockStore: lockStore{}}
			b := &shard.Block{Layout: &shard.Layout{Shard: 2, Delay: 60, Chains: map[uint64]shard.Chain{1: {}, 2: {Activation: 180}}}, Placeholder: true}
			for h := uint64(1); h <= 240; h++ {
				b.Slot = 180 + h
				b.ParentSnapshot = nil
				if h == 120 {
					raw := shard.AppendMembers(nil, inherited)
					for _, bad := range [][]byte{nil, raw[:len(raw)-1], append(bytes.Clone(raw), 0), shard.AppendMembers(nil, inherited[:20])} {
						b.ParentSnapshot = bad
						if err := e.BeginBlock(ctx, st, b); err == nil || len(st.lockStore) != 0 {
							t.Fatal("invalid snapshot installed")
						}
					}
					b.ParentSnapshot = raw
				}
				if h == 121 && seed {
					var rows []Ranked
					for i, m := range next {
						rows = append(rows, Ranked{Member: m, Candidate: asset.Address{byte(i + 1)}, Stake: asset.Units(1)})
					}
					data, err := wirecodec.Marshal(rows)
					if err != nil {
						t.Fatal(err)
					}
					st.lockStore[rankingKey] = data
				}
				if err := e.BeginBlock(ctx, st, b); err != nil {
					t.Fatalf("h%d: %v", h, err)
				}
				if h < 120 {
					if len(st.lockStore) != 0 {
						t.Fatal("early state")
					}
					continue
				}
				if h == 121 {
					var snap TermSnapshot
					want := TermInsufficient
					if seed {
						want = TermElected
					}
					if err := wirecodec.Unmarshal(st.lockStore[termKey(1)], &snap); err != nil || snap.Status != want || snap.LockedAt != 121 || snap.Start != 240 {
						t.Fatalf("snapshot %+v %v", snap, err)
					}
				}
				g, err := shard.ReadGoverned(ctx, st.Get)
				if err != nil {
					t.Fatal(err)
				}
				_, got := g.At(h)
				want := inherited
				if seed && h == 240 {
					want = next
				}
				if shard.SetID(got) != shard.SetID(want) {
					t.Fatalf("wrong roster at %d", h)
				}
			}
		})
	}
}
