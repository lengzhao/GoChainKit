package height

import (
	"context"
	"errors"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"testing"
)

type block struct {
	id, parent core.ID
	height     uint64
}

func (b block) ID() core.ID { return b.id }

type protocol struct{ core.BlockCodec }

func (protocol) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "height", Version: "1", Network: "test"}
}
func (protocol) Parent(b core.Block) (core.ID, error)     { return b.(block).parent, nil }
func (protocol) BlockHeight(b core.Block) (uint64, error) { return b.(block).height, nil }

type ledger struct {
	core.ChainStore
	blocks map[core.ID]block
	owner  *core.LedgerIdentity
}

func (l ledger) Protocol() core.ProtocolDescriptor     { return protocol{}.Protocol() }
func (l ledger) LedgerID() *core.LedgerIdentity        { return l.owner }
func (l ledger) Head(context.Context) (core.ID, error) { panic("must not read canonical head") }
func (l ledger) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	b, ok := l.blocks[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	return b, nil
}
func TestHeightAnchoredSideBranch(t *testing.T) {
	l := ledger{blocks: map[core.ID]block{"g": {"g", "", 0}, "a": {"a", "g", 1}, "b": {"b", "g", 1}, "tip": {"tip", "b", 2}}, owner: core.NewLedgerIdentity()}
	q, e := New(Config{}, Deps{Protocol: protocol{}, Ledger: l})
	if e != nil {
		t.Fatal(e)
	}
	b, e := q.AtHeight(context.Background(), "tip", 1)
	if e != nil || b.ID() != "b" {
		t.Fatal(b, e)
	}
	for _, c := range []struct {
		id core.ID
		h  uint64
	}{{"absent", 0}, {"a", 2}, {"", 0}} {
		if _, e = q.AtHeight(context.Background(), c.id, c.h); !errors.Is(e, core.ErrNotFound) {
			t.Fatal(c, e)
		}
	}
	l.blocks["tip"] = block{"tip", "b", 3}
	if _, e = q.AtHeight(context.Background(), "tip", 1); e == nil {
		t.Fatal("bad height accepted")
	}
}

// indexedLedger offers chain.AncestorIndex and counts block reads.
type indexedLedger struct {
	ledger
	reads *int
	none  bool
}

func (l indexedLedger) Block(ctx context.Context, id core.ID) (core.Block, error) {
	*l.reads++
	return l.ledger.Block(ctx, id)
}
func (l indexedLedger) LedgerHeight(_ context.Context, id core.ID) (uint64, error) {
	if l.none {
		return 0, chaincap.ErrNoHeightIndex
	}
	b, ok := l.blocks[id]
	if !ok {
		return 0, core.ErrNotFound
	}
	return b.height - 10, nil // protocol heights start at 10 here
}
func (l indexedLedger) AncestorAt(_ context.Context, id core.ID, h uint64) (core.ID, error) {
	for {
		b, ok := l.blocks[id]
		if !ok || b.height-10 < h {
			return "", core.ErrNotFound
		}
		if b.height-10 == h {
			return id, nil
		}
		id = b.parent
	}
}

// GCK-18: with a ledger height index the query reads only the anchor and the
// answer, keeps the anchored semantics and MaxDepth, and falls back to the
// walk when the ledger has no index.
func TestHeightUsesLedgerIndex(t *testing.T) {
	ctx := context.Background()
	blocks := map[core.ID]block{"g": {"g", "", 10}, "a": {"a", "g", 11}, "b": {"b", "g", 11}, "c": {"c", "b", 12}}
	parent := core.ID("c")
	for i := 13; i < 60; i++ {
		id := core.ID("x" + string(rune('A'+i)))
		blocks[id] = block{id, parent, uint64(i)}
		parent = id
	}
	reads := 0
	l := indexedLedger{ledger: ledger{blocks: blocks, owner: core.NewLedgerIdentity()}, reads: &reads}
	q, _ := New(Config{MaxDepth: 49}, Deps{Protocol: protocol{}, Ledger: l})
	b, err := q.AtHeight(ctx, parent, 11)
	if err != nil || b.ID() != "b" || reads != 2 {
		t.Fatal(b, err, reads)
	}
	if b, err = q.AtHeight(ctx, "a", 10); err != nil || b.ID() != "g" {
		t.Fatal(b, err)
	}
	for _, c := range []struct {
		id   core.ID
		h    uint64
		want error
	}{{"a", 12, core.ErrNotFound}, {"g", 9, core.ErrNotFound}, {parent, 10, core.ErrFull}, {"absent", 1, core.ErrNotFound}} {
		if _, err = q.AtHeight(ctx, c.id, c.h); !errors.Is(err, c.want) {
			t.Fatal(c, err)
		}
	}
	walk, _ := New(Config{MaxDepth: 49}, Deps{Protocol: protocol{}, Ledger: indexedLedger{ledger: l.ledger, reads: &reads, none: true}})
	reads = 0
	if b, err = walk.AtHeight(ctx, parent, 11); err != nil || b.ID() != "b" || reads < 40 {
		t.Fatal("fallback walk", b, err, reads)
	}
	if _, err = walk.AtHeight(ctx, parent, 10); !errors.Is(err, core.ErrFull) {
		t.Fatal(err)
	}
}
