package storage

import (
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

type idBlock core.ID

func (b idBlock) ID() core.ID { return core.ID(b) }

func TestBlockCacheBoundsAndGuards(t *testing.T) {
	c := newBlockCache()
	c.put("a", 10, idBlock("a"))
	if c.get("a", 10) == nil {
		t.Fatal("cached block not returned")
	}
	if c.get("a", 11) != nil {
		t.Fatal("block served for different stored bytes")
	}
	for i := range blockCacheSize {
		c.put(core.ID(rune('b'+i)), 1, idBlock("x"))
	}
	if c.get("a", 10) != nil || len(c.m) != blockCacheSize {
		t.Fatal("cache not bounded")
	}
	var none *blockCache
	none.put("a", 1, idBlock("a"))
	if none.get("a", 1) != nil {
		t.Fatal("nil cache returned a block")
	}
}
