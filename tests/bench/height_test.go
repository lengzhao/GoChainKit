package bench

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	height "github.com/lengzhao/GoChainKit/api/height"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	router "github.com/lengzhao/GoChainKit/network/router"
	replication "github.com/lengzhao/GoChainKit/replication"
)

func heightSpec(mode string, h int) fixtureSpec {
	return fixtureSpec{mode: mode, blocks: h, txs: heightTxs, keySpace: heightKeys}
}

// BenchmarkChainHeight measures per-operation cost against chains of growing
// height with constant state (~1000 entries, 10 tx/block), so any growth is
// attributable to height alone. linear is the single preset (kv), branch the
// pow preset (powkv + cumulative work). Sub-benchmarks:
//
//	produce      build + store one block on the head (preset production path)
//	import       replication/importer of a peer block: execute, validate, store
//	head         Ledger.Head
//	at-height    api/height anchored walk from the head to genesis / tip-10
//	sync-cold    first chain/sync/v1 page after start (canonical index build)
//	sync-page    32-block page served from the cached index (from genesis, near tip)
func BenchmarkChainHeight(b *testing.B) {
	for _, h := range envInts(b, "GCK_BENCH_HEIGHTS", []int{1_000, 10_000}) {
		for _, mode := range []string{modeLinear, modeBranch} {
			spec := heightSpec(mode, h)
			prefix := fmt.Sprintf("%s/height=%d", mode, h)
			b.Run(prefix+"/produce", func(b *testing.B) {
				n, _ := openFixture(b, spec)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					n.queue(b, heightTxs, heightKeys, 64)
					b.StartTimer()
					n.produce(b)
				}
			})
			b.Run(prefix+"/head", func(b *testing.B) {
				n, _ := openFixture(b, spec)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := n.store.Head(n.ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
			if mode != modeBranch {
				continue // the kv protocol exposes no ancestry: no import, height query or sync
			}
			b.Run(prefix+"/import", func(b *testing.B) { benchImport(b, spec) })
			b.Run(prefix+"/at-height", func(b *testing.B) { benchAtHeight(b, spec) })
			b.Run(prefix+"/sync-cold", func(b *testing.B) { benchSyncCold(b, spec) })
			b.Run(prefix+"/sync-page", func(b *testing.B) { benchSyncPage(b, spec) })
		}
	}
}

// benchImport produces blocks on a copy (untimed) and imports them into a
// second copy of the same chain through replication/importer without a result, the
// path a synced peer block takes.
func benchImport(b *testing.B, spec fixtureSpec) {
	src, _ := openFixture(b, spec)
	dst, _ := openFixture(b, spec)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		src.queue(b, heightTxs, heightKeys, 64)
		src.produce(b)
		blk, err := src.store.Block(src.ctx, src.head(b))
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := dst.imp.Import(dst.ctx, blk, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func benchAtHeight(b *testing.B, spec fixtureSpec) {
	for _, target := range []string{"genesis", "tip-10"} {
		b.Run(target, func(b *testing.B) {
			n, _ := openFixture(b, spec)
			idx, err := height.New(height.Config{}, height.Deps{Protocol: n.bp(), Ledger: n.store})
			if err != nil {
				b.Fatal(err)
			}
			head := n.head(b)
			want := uint64(0)
			if target != "genesis" {
				want = n.height(b, head) - 10
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				blk, err := idx.AtHeight(n.ctx, head, want)
				if err != nil {
					b.Fatal(err)
				}
				_ = blk
			}
		})
	}
}

// loopNetwork is the transport stand-in: it hands a routed frame from a
// fixed peer straight to the real router, so the measured path is router
// dispatch + chain/sync/v1 handling + ledger reads, without socket IO.
type loopNetwork struct {
	networkcap.Network
	proto   core.ProtocolDescriptor
	handler networkcap.Handler
}

func (n *loopNetwork) Protocol() core.ProtocolDescriptor { return n.proto }
func (n *loopNetwork) Handle(h networkcap.Handler) error { n.handler = h; return nil }
func (n *loopNetwork) Peers() []string                   { return nil }
func (n *loopNetwork) Request(ctx context.Context, peer string, b []byte) ([]byte, error) {
	return n.handler(ctx, peer, b)
}

// syncWire mirrors the CBOR message on replication.SyncRoute.
type syncWire struct {
	Descriptor   core.ProtocolDescriptor
	Cursor       []byte
	Locator      [][]byte
	Blocks       [][]byte
	Transactions [][]byte
	Height       *uint64 `json:",omitempty"`
}

// syncServer runs replication/sync over a real router until stop is called.
type syncServer struct {
	r    *router.Router
	stop func()
}

func startSync(b *testing.B, n *node) *syncServer {
	net := &loopNetwork{proto: n.proto.Protocol()}
	r, err := router.New(router.Config{}, router.Deps{Network: net})
	if err != nil {
		b.Fatal(err)
	}
	if err := r.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	rep, err := replication.NewSync(replication.SyncConfig{Interval: "1h"}, replication.SyncDeps{
		Router: r, Rules: n.proto.(replication.SyncProtocol), Ledger: n.store, Pool: n.pool, Network: net, Importer: n.imp,
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = rep.Run(ctx); close(done) }()
	// Wait for the route: a request with a foreign descriptor is rejected by
	// the handler before it touches the chain index.
	probe, err := wirecodec.Marshal(syncWire{})
	if err != nil {
		b.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		_, err := r.Request(context.Background(), "peer", replication.SyncRoute, probe)
		if err != nil && !strings.Contains(err.Error(), "route unavailable") {
			break
		}
		if time.Now().After(deadline) {
			b.Fatal("sync route not registered")
		}
		time.Sleep(time.Millisecond)
	}
	return &syncServer{r: r, stop: func() {
		cancel()
		<-done
		_ = r.Stop(context.Background())
	}}
}

func (s *syncServer) page(b *testing.B, n *node, req syncWire) syncWire {
	req.Descriptor = n.proto.Protocol()
	raw, err := wirecodec.Marshal(req)
	if err != nil {
		b.Fatal(err)
	}
	out, err := s.r.Request(context.Background(), "peer", replication.SyncRoute, raw)
	if err != nil {
		b.Fatal(err)
	}
	var resp syncWire
	if err := wirecodec.Unmarshal(out, &resp); err != nil {
		b.Fatal(err)
	}
	if len(resp.Blocks) == 0 {
		b.Fatal("empty sync page")
	}
	return resp
}

// benchSyncCold: the first request after start builds the canonical index by
// walking and decoding the whole chain.
func benchSyncCold(b *testing.B, spec fixtureSpec) {
	n, _ := openFixture(b, spec)
	genesis := n.ancestor(b, n.head(b), int(n.height(b, n.head(b))))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s := startSync(b, n)
		b.StartTimer()
		s.page(b, n, syncWire{Locator: [][]byte{[]byte(genesis)}})
		b.StopTimer()
		s.stop()
		b.StartTimer()
	}
}

func benchSyncPage(b *testing.B, spec fixtureSpec) {
	n, _ := openFixture(b, spec)
	head := n.head(b)
	genesis := n.ancestor(b, head, int(n.height(b, head)))
	nearTip := n.ancestor(b, head, 33)
	s := startSync(b, n)
	defer s.stop()
	s.page(b, n, syncWire{Locator: [][]byte{[]byte(genesis)}}) // warm the index
	for _, c := range []struct {
		name string
		req  syncWire
	}{
		{"from-genesis", syncWire{Locator: [][]byte{[]byte(genesis)}}},
		{"near-tip", syncWire{Cursor: []byte(nearTip), Locator: [][]byte{[]byte(genesis)}}},
	} {
		b.Run(c.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				s.page(b, n, c.req)
			}
		})
	}
}
