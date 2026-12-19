package neighbor

import (
	"strconv"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

func TestDerivedCacheIsolationAndEviction(t *testing.T) {
	var c listCache
	k := listKey{1, "first", 2}
	data := [][]byte{{1}}
	c.put(k, data)
	data[0][0] = 2
	got, ok := c.get(k)
	if !ok || got[0][0] != 1 {
		t.Fatal("input alias")
	}
	got[0][0] = 3
	c.put(k, data)
	if again, ok := c.get(k); !ok || again[0][0] != 1 || c.size != 1 {
		t.Fatal("mutable or double-counted cached list")
	}
	for i := range maxCachedLists {
		c.put(listKey{1, core.ID(strconv.Itoa(i)), 2}, nil)
	}
	if c.has(k) || c.size != 0 || len(c.items) != maxCachedLists {
		t.Fatal("wrong FIFO eviction")
	}
}
