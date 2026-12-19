package system

import (
	"context"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
)

// A midpoint lock may only read the index and the existing roster.
type lockStore map[string][]byte

func (s lockStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	switch key {
	case rankingKey, shard.PendingKey, shard.MembersKey:
		b, ok := s[key]
		return b, ok, nil
	default:
		return nil, false, fmt.Errorf("unexpected lock read %q", key)
	}
}
func (s lockStore) Set(_ context.Context, k string, b []byte) error { s[k] = b; return nil }
func (s lockStore) Delete(_ context.Context, k string) error        { delete(s, k); return nil }

func TestLockReadsOnlyRankingAndRoster(t *testing.T) {
	e := New(&ShardConfig{ID: 1, Election: &ElectionConfig{TermSlots: 60, Seats: 1, MinSelfStake: asset.Units(1)}}, nil)
	rows := []Ranked{{Candidate: asset.Address{1}, Stake: asset.Units(9), Member: validator.Member{ID: "first", Key: signer.PublicKey{Algorithm: "ed25519", Bytes: make([]byte, 32)}}}, {Candidate: asset.Address{2}, Stake: asset.Units(4)}}
	data, err := wirecodec.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	st := lockStore{rankingKey: data}
	if err = e.lock(context.Background(), st, 1, 30); err != nil {
		t.Fatal(err)
	}
	var term TermSnapshot
	if err = wirecodec.Unmarshal(st[termKey(1)], &term); err != nil || len(term.Members) != 1 || term.Members[0].Member.ID != "first" {
		t.Fatalf("%+v %v", term, err)
	}
}
