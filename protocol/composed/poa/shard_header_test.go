package poa

import (
	"bytes"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func TestShardHeaderExecutionAndConfirmation(t *testing.T) {
	t.Run("full", func(t *testing.T) { testShardRoundtrip(t, true) })
	t.Run("trusted", func(t *testing.T) { testShardRoundtrip(t, false) })
}
func testShardRoundtrip(t *testing.T, full bool) {
	n := newNeighborNetWith(t, neighborSpec{compact: true, full: full, k: 3, balances: [2]uint64{100, 0}})
	n.transfer()
	for h := 1; h <= 6; h++ {
		for s, c := range n.shards {
			if err := n.syncs[s].Prefetch(n.ctx); err != nil {
				t.Fatal(err)
			}
			c.now += clusterSlot
			producer := c.nodes[(h-1)%len(c.nodes)]
			b, e := c.produce(producer)
			if e != nil {
				t.Fatalf("shard %d height %d: %v", s+1, h, e)
			}
			raw, e := producer.p.EncodeBlock(b)
			if e != nil {
				t.Fatal(e)
			}
			if !bytes.Contains(raw, []byte(`"Signature":`)) {
				t.Fatalf("signature missing: %s", raw)
			}
			for _, key := range []string{"Proof", "Timestamp", "Finality", "Consensus", "Outbox", "Links", "Timeout", "View"} {
				if bytes.Contains(raw, []byte("\""+key+"\"")) {
					t.Fatalf("unexpected %s in %s", key, raw)
				}
			}
			if h == 1 {
				for _, bad := range [][]byte{
					bytes.Replace(raw, []byte("\"Version\":3"), []byte("\"Version\":2"), 1),
					bytes.Replace(raw, []byte("\"NeighborRefs\":["), []byte("\"NeighborRefs\":[null,"), 1),
					bytes.Replace(raw, []byte(`"ProducerIndex":0`), []byte(`"ProducerIndex":1`), 1),
					bytes.Replace(raw, []byte(`"Height":1`), []byte(`"Height":1,"Timestamp":1`), 1),
					bytes.Replace(raw, []byte(`"Version":3`), []byte(`"Version":1`), 1),
				} {
					altered, err := producer.p.DecodeBlock(bad)
					if err == nil {
						parent, err := producer.store.Block(n.ctx, c.genesis)
						if err != nil {
							t.Fatal(err)
						}
						if producer.p.ValidateSeal(n.ctx, producer.store, parent, altered) == nil {
							t.Fatalf("accepted changed header: %s", bad)
						}
					}
				}
			}
			for _, node := range c.nodes {
				decoded, e := node.p.DecodeBlock(raw)
				if e != nil || decoded.ID() != b.ID() {
					t.Fatalf("roundtrip %v %s", e, raw)
				}
				env, _ := composed.Unwrap(decoded)
				if env.Header.Timestamp != c.now || env.Header.Version != composed.ShardHeaderVersion {
					t.Fatalf("restored header %+v", env.Header)
				}
				if e = c.deliver(node, decoded); e != nil {
					t.Fatalf("import: %v", e)
				}
			}
			c.pool = nil
		}
	}
	c := n.shards[1]
	head := c.head(c.nodes[0])
	if got := u64(n.account(1, head.ID(), n.user.addr).Balance); got != 1 {
		t.Fatalf("recipient balance %d", got)
	}
	cp, e := Confirmed(n.ctx, head, func(id core.ID) (composed.Envelope, error) { return c.block(c.nodes[0], id), nil })
	if e != nil || cp.Height != 3 || core.ID(cp.ID) != n.atHeight(1, 3) {
		t.Fatalf("confirmation %+v %v", cp, e)
	}
}
