package mempool

import (
	"errors"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

type slotTx struct {
	id   core.ID
	slot string
	bid  int
}

func (s slotTx) ID() core.ID                           { return s.id }
func (s slotTx) ReplacementKey() string                { return s.slot }
func (s slotTx) CanReplace(prev core.Transaction) bool { return prev.(slotTx).bid < s.bid }

func TestReplacementAtCapacity(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 2, MaxBytes: 10, MaxPerSender: 1, MaxDeferred: 2, DeferredTTL: "1m"})
	p := f.pool
	add := func(id core.ID, slot string, bid, size int) error {
		return p.insert(entry{tx: slotTx{id, slot, bid}, id: id, sender: slot, data: make([]byte, size), deferred: true})
	}
	if err := add("a", "first", 1, 4); err != nil {
		t.Fatal(err)
	}
	if err := add("b", "second", 2, 6); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(40 * time.Second)
	if !errors.Is(add("bad", "second", 1, 5), core.ErrReplacement) || !errors.Is(add("big", "second", 4, 7), core.ErrFull) {
		t.Fatal("invalid replacement")
	}
	if !p.ids["b"] || p.bytes != 10 || p.deferred != 2 {
		t.Fatal("failed replacement changed membership")
	}
	if err := add("c", "second", 3, 5); err != nil {
		t.Fatal(err)
	}
	if p.ids["b"] || !p.ids["c"] || p.bytes != 9 || p.senders["second"] != 1 || p.deferred != 2 {
		t.Fatal("broken counters")
	}
	if err := p.Remove(t.Context(), []core.ID{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if err := add("d", "second", 5, 6); err != nil {
		t.Fatal(err)
	}
	p.expire(f.clock.Add(21 * time.Second))
	if len(p.entries) != 0 || len(p.slots) != 0 || p.bytes != 0 {
		t.Fatal("replacement extended TTL or left stale index")
	}
}
