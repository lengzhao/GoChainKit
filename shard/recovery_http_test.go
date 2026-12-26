package shard

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/api"
	web "github.com/lengzhao/GoChainKit/api/http"
	hc "github.com/lengzhao/GoChainKit/cap/http"
	"github.com/lengzhao/GoChainKit/cap/query"
	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node"
)

type recoveryQuery struct {
	api.PublicQuery
	owner *core.LedgerIdentity
	calls atomic.Int32
}

func (q *recoveryQuery) LedgerID() *core.LedgerIdentity { return q.owner }
func (q *recoveryQuery) SubmitEncoded(context.Context, []byte) (query.Admission, error) {
	q.calls.Add(1)
	return query.Admission{}, nil
}

func (q *recoveryQuery) Protocol() core.ProtocolDescriptor { return (&testRoot{}).Protocol() }
func (q *recoveryQuery) Routes() []hc.Route                { return q.RecoveryRoutes() }
func (q *recoveryQuery) RecoveryRoutes() []hc.Route {
	return []hc.Route{{Pattern: "GET /recovery", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })}}
}

type recoveryHost struct {
	core.ConsensusHost
	owner *core.LedgerIdentity
}

func (h recoveryHost) LedgerID() *core.LedgerIdentity { return h.owner }

type recoveryConsensus struct{}

func (recoveryConsensus) Run(ctx context.Context, _ core.ConsensusHost) error {
	<-ctx.Done()
	return ctx.Err()
}

type recoveryRoot struct {
	testRoot
	owner *core.LedgerIdentity
}

func (r *recoveryRoot) LedgerID() *core.LedgerIdentity { return r.owner }

type recoveryHub struct {
	startupHub
	reg sc.Registration
}

func (h *recoveryHub) FinalizedRoster(context.Context, uint64, uint64) (core.ID, []byte, error) {
	return core.ID(h.reg.ParentBlock), h.reg.AnchorRoster, nil
}

type recoverySubscription struct {
	topo *Topology
	stop func()
}

func (s *recoverySubscription) Start(context.Context) error {
	var err error
	s.stop, err = s.topo.Subscribe(func(context.Context, *sc.NeighborUpdate) (func(bool), error) { return nil, nil })

	return err
}
func (s *recoverySubscription) Stop(context.Context) error { s.stop(); return nil }

func TestRecoveryHTTP(t *testing.T) {
	for _, mode := range []string{"success", "ahead", "prefix"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			m := sample(1, 21)
			m.Profile = "account-batchbft"
			m.DelaySeconds = 120
			m.Management.PublicitySlots = 24
			m.Election = &Election{TermSlots: 240, Seats: 21, MinSelfStake: m.Management.CreateFee, RootMinSelfStake: m.Management.CreateFee}
			raw, err := m.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			cfg := TopologyConfig{Manifest: string(raw), File: t.TempDir() + "/state"}
			topo, err := NewTopology(cfg, struct{}{})
			if err != nil {
				t.Fatal(err)
			}
			reg := sc.Registration{Sequence: 1, ID: 2, Parent: 1, Activation: 180, Slot: 23, Tx: []byte("original"), ParentBlock: bytes.Repeat([]byte{42}, 32), AnchorRoster: sc.AppendMembers(nil, m.Shards[0].Validators())}
			if _, err = topo.Advance(ctx, []sc.Registration{reg}, 167); err != nil {
				t.Fatal(err)
			}
			topo, err = NewTopology(cfg, struct{}{})
			if err != nil {
				t.Fatal(err)
			}
			hub := &recoveryHub{startupHub: startupHub{failed: make(chan error, 1)}, reg: reg}
			root := &recoveryRoot{owner: core.NewLedgerIdentity()}
			entered, release := make(chan struct{}), make(chan struct{})
			x := &Expander{static: map[uint64]bool{1: true}, d: ExpanderDeps{Topology: topo, Root: root, Hub: hub, Registry: func(context.Context, core.StateReader) ([]sc.Registration, error) {
				r := reg
				r.ParentBlock = nil
				r.AnchorRoster = nil
				if mode == "prefix" {
					r.Tx = []byte("other")
				}
				return []sc.Registration{r}, nil
			}}, confirmed: func(ctx context.Context, _ core.ID) (uint64, core.ID, error) {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return 0, "", ctx.Err()
				}
				if mode == "ahead" {
					return 143, "confirmed", nil
				}
				return 167, "confirmed", nil
			}}
			makeNode := func(owner *core.LedgerIdentity, resources ...core.Lifecycle) (ReadyNode, *web.Server, *recoveryQuery) {
				q := &recoveryQuery{owner: owner}
				srv, err := web.New(web.Config{Listen: "127.0.0.1:0"}, web.Deps{Query: q, Modules: []hc.RouteProvider{q}})
				if err != nil {
					t.Fatal(err)
				}
				n, err := node.NewRunner(node.RunnerConfig{}, node.RunnerDeps{Ledger: q, Host: recoveryHost{owner: owner}, Consensus: recoveryConsensus{}, Resources: append(resources, srv), Workers: []node.Worker{srv}})
				if err != nil {
					t.Fatal(err)
				}
				return n.(ReadyNode), srv, q
			}
			sub := &recoverySubscription{topo: topo}
			child, cs, cq := makeNode(core.NewLedgerIdentity(), sub)
			exited := make(chan struct{})
			x.children = newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, _ uint64, _ Endpoint, ready func(bool)) error {
				defer close(exited)
				return child.RunReady(ctx, ready)
			})
			parent, ps, pq := makeNode(root.owner, x)
			done := make(chan error, 1)
			go func() { done <- parent.Run(ctx) }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			wait := func(ok func() bool) {
				t.Helper()
				for !ok() {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(time.Millisecond):
					}
				}
			}
			wait(func() bool { return len(cs.Addresses()) > 0 })
			route := func() string { x.children.mu.Lock(); defer x.children.mu.Unlock(); return x.children.running[2].api }
			urls := []string{ps.Addresses()[0], cs.Addresses()[0]}
			check := func(want int) {
				for _, url := range urls {
					req, err := http.NewRequestWithContext(ctx, "POST", url+"/v1/transactions", strings.NewReader(`{"data":"AQ=="}`))
					if err != nil {
						t.Fatal(err)
					}
					res, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					res.Body.Close()
					if res.StatusCode != want {
						t.Fatalf("%s: %d want %d", url, res.StatusCode, want)
					}
				}
			}
			check(503)
			for _, url := range urls {
				req, err := http.NewRequestWithContext(ctx, "GET", url+"/recovery", nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != 204 {
					t.Fatal("recovery route unavailable", resp.StatusCode)
				}
			}
			if route() != "" || cq.calls.Load() != 0 || pq.calls.Load() != 0 {
				t.Fatal("premature admission")
			}
			close(release)
			if mode == "success" {
				wait(func() bool { return route() != "" })
				check(202)
				if cq.calls.Load() != 1 || pq.calls.Load() != 1 {
					t.Fatal("missing submission")
				}
				cancel()
			}
			err = <-done
			if mode == "success" && err != nil || mode != "success" && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
				t.Fatal(err)
			}
			select {
			case <-exited:
			default:
				t.Fatal("child still active")
			}
			if route() != "" || len(topo.watchers) != 0 {
				t.Fatal("route or subscription leaked")
			}
			for _, url := range urls {
				if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), time.Second); err == nil {
					conn.Close()
					t.Fatal("listener leaked")
				}
			}
		})
	}
}
