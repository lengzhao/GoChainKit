package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	gw "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/gateway"
	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	_ "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	_ "github.com/lengzhao/GoChainKit/network"
	_ "github.com/lengzhao/GoChainKit/network/identity"
	_ "github.com/lengzhao/GoChainKit/network/router"
	_ "github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	_ "github.com/lengzhao/GoChainKit/replication"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
	shardaccount "github.com/lengzhao/GoChainKit/shard/account"
	_ "github.com/lengzhao/GoChainKit/shard/accountpoa"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
	"github.com/lengzhao/pluginkit/build"
)

// Automatic activation (root-management.md §3, 分片 P0-3): nodes adopt the
// root's registrations from finalized root state only, the activation table
// is certain only through root finality + publicity, and every consumer of
// the table waits beyond that horizon instead of guessing.

func newTopology(t *testing.T, mf *shard.Manifest, file string) *shard.Topology {
	t.Helper()
	raw, e := mf.Marshal()
	if e != nil {
		t.Fatal(e)
	}
	topo, e := shard.NewTopology(shard.TopologyConfig{Manifest: string(raw), File: file}, struct{}{})
	if e != nil {
		t.Fatal(e)
	}
	return topo
}

func registrations(t *testing.T, state map[string][]byte) []shardcap.Registration {
	t.Helper()
	regs, e := system.ReadRegistrations(context.Background(), modeltest.Reader(state))
	if e != nil {
		t.Fatal(e)
	}
	for i := range regs {
		regs[i].ParentBlock = bytes.Repeat([]byte{byte(regs[i].ID)}, 32)
	}
	return regs
}

func snapshot(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func beyond(t *testing.T, topo *shard.Topology, slot uint64) {
	t.Helper()
	if _, e := topo.Table(slot); !errors.Is(e, shardcap.ErrUnavailable) {
		t.Fatalf("slot %d (horizon %d): %v, want ErrUnavailable", slot, topo.Horizon(), e)
	}
}

// TestTopologyAdoptsFinalizedRegistrations walks one node's topology
// through the root's life: registrations visible only in unfinalized state
// are not adopted; adoption moves the horizon to root finality + publicity;
// repeated and stale notifications change nothing; sparse IDs (6, then 13
// under it) take registration-order ordinals; the adoption survives a
// restart; and a contradicting registry leaves the horizon where it was.
func TestTopologyAdoptsFinalizedRegistrations(t *testing.T) {
	f := newGrowFixture(t, false) // shards 1–3, publicity 100
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "topology.json")
	topo := newTopology(t, f.mf, file)
	var seen [][]uint64
	stop, err := topo.Subscribe(func(_ context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
		added := u.Added
		var ids []uint64
		for _, s := range added {
			ids = append(ids, s.ID)
		}
		return func(commit bool) {
			if commit {
				seen = append(seen, ids)
			}
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if topo.Horizon() != 100 {
		t.Fatalf("fresh horizon %d, want publicity 100 (root final at genesis)", topo.Horizon())
	}
	if _, e := topo.Table(100); e != nil {
		t.Fatal(e)
	}
	beyond(t, topo, 101)

	// Shard 6 (left child of 3) registered by the root block of slot 10.
	snap, _ := topo.Snapshot(100)
	before := snapshot(f.state)
	if id, e := f.create(10, 3, false); e != nil || id != 6 {
		t.Fatalf("create 6: %d %v", id, e)
	}
	// Not final yet: the finalized state (slot 9) has no registration.
	if added, e := topo.Advance(ctx, registrations(t, before), 9); e != nil || len(added) != 0 {
		t.Fatalf("unfinalized registration adopted: %v %v", added, e)
	}
	if topo.Horizon() != 109 || topo.Manifest().Has(6) {
		t.Fatalf("horizon %d, has 6 %v", topo.Horizon(), topo.Manifest().Has(6))
	}
	if unchanged, e := topo.Snapshot(109); e != nil || unchanged != snap {
		t.Fatal("snapshot replaced without topology change")
	}
	beyond(t, topo, 110+f.mf.Delay())
	// Final: adopted, with the genesis the offline derivation computes.
	regs := registrations(t, f.state)
	added, e := topo.Advance(ctx, regs, 10)
	if e != nil || !slices.Equal(added, []uint64{6}) {
		t.Fatalf("adopt 6: %v %v", added, e)
	}
	if grown, e := topo.Snapshot(110); e != nil || grown == snap || snap.Copy()[6].Activation != 0 {
		t.Fatal("snapshot isolation")
	}
	table, e := topo.Table(110)
	if e != nil {
		t.Fatal(e)
	}
	layouts, e := shard.Layouts(f.adopt())
	if e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(table, layouts[6].Chains) || table[6].Activation != 110+f.mf.Delay() {
		t.Fatalf("adopted table %v, want %v", table, layouts[6].Chains)
	}
	beyond(t, topo, 111)
	// Repeated and stale notifications are no-ops.
	for _, final := range []uint64{10, 10, 5} {
		if added, e := topo.Advance(ctx, regs, final); e != nil || len(added) != 0 {
			t.Fatalf("repeat at %d: %v %v", final, added, e)
		}
	}
	if topo.Horizon() != 110 || len(seen) != 2 || !slices.Equal(seen[1], []uint64{6}) {
		t.Fatalf("horizon %d, watcher calls %v", topo.Horizon(), seen)
	}
	if _, e := topo.Advance(ctx, regs, 60); e != nil || topo.Horizon() != 160 {
		t.Fatalf("horizon %d: %v", topo.Horizon(), e)
	}

	// Sparse IDs: 13 (right child of 6) once 6 is active.
	if id, e := f.create(160, 6, true); e != nil || id != 13 {
		t.Fatalf("create 13: %d %v", id, e)
	}
	regs = registrations(t, f.state)
	if added, e := topo.Advance(ctx, regs, 161); e != nil || !slices.Equal(added, []uint64{13}) {
		t.Fatalf("adopt 13: %v %v", added, e)
	}
	if k6, _ := topo.Ordinal(6); k6 != 0 {
		t.Fatalf("ordinal of 6: %d", k6)
	}
	if k13, _ := topo.Ordinal(13); k13 != 1 {
		t.Fatalf("ordinal of 13: %d", k13)
	}
	if _, ok := topo.Ordinal(3); ok {
		t.Fatal("initial shard 3 has a registration ordinal")
	}
	if got := topo.Manifest().IDs(); !slices.Equal(got, []uint64{1, 2, 3, 6, 13}) {
		t.Fatalf("shards %v", got)
	}

	// Restart: the persisted adoption is the starting point.
	again := newTopology(t, f.mf, file)
	t1, _ := topo.Table(0)
	t2, _ := again.Table(0)
	if again.Horizon() != topo.Horizon() || !reflect.DeepEqual(t1, t2) || !reflect.DeepEqual(again.Registrations(), topo.Registrations()) {
		t.Fatalf("restart: horizon %d/%d", again.Horizon(), topo.Horizon())
	}

	// A registry contradicting the adoption fails and moves nothing: no
	// shard may build or judge a block past the old horizon.
	h := topo.Horizon()
	bad := slices.Clone(regs)
	bad[0].Activation++
	for name, r := range map[string][]shardcap.Registration{"changed activation": bad, "shrunk": regs[:1]} {
		if _, e := topo.Advance(ctx, r, 500); e == nil {
			t.Fatalf("%s accepted", name)
		}
		if topo.Horizon() != h {
			t.Fatalf("%s moved the horizon to %d", name, topo.Horizon())
		}
		beyond(t, topo, h+1)
	}
}

// TestTopologyPendingConfiguredShards: a member configured from a grown
// manifest syncs the root from genesis. Its configured shards wait for
// their registrations until the horizon would reach their activation; a
// shard the finalized root never registered stops the horizon there.
func TestTopologyPendingConfiguredShards(t *testing.T) {
	f := newGrowFixture(t, false)
	ctx := context.Background()
	if _, e := f.create(10, 3, false); e != nil {
		t.Fatal(e)
	}
	grown := f.adopt()
	topo := newTopology(t, grown, filepath.Join(t.TempDir(), "topology.json"))
	if _, e := topo.Advance(ctx, nil, 9); e != nil || topo.Horizon() != 109 {
		t.Fatalf("pending shard 6: horizon %d, %v", topo.Horizon(), e)
	}
	if _, e := topo.Advance(ctx, nil, 60); e == nil || !strings.Contains(e.Error(), "not registered") {
		t.Fatalf("unregistered shard 6 past its activation: %v", e)
	}
	beyond(t, topo, 110)
	if _, e := topo.Advance(ctx, registrations(t, f.state), 60); e != nil || topo.Horizon() != 160 {
		t.Fatalf("confirmed: horizon %d, %v", topo.Horizon(), e)
	}
}

// TestDynamicTopologyConsumers: the protocol of shard 3 waits beyond the
// horizon and sees its new child's edge from the activation slot; the
// neighbor verifier and the neighbor sync of shard 3 add shard 6 when it is
// adopted, before the horizon admits its activation slot.
func TestDynamicTopologyConsumers(t *testing.T) {
	f := newGrowFixture(t, false)
	ctx := context.Background()
	topo := newTopology(t, f.mf, filepath.Join(t.TempDir(), "topology.json"))
	layouts, e := shard.Layouts(f.mf)
	if e != nil {
		t.Fatal(e)
	}
	l3 := layouts[3]

	// Protocol of shard 3 under the topology.
	s3, _ := f.mf.Shard(3)
	engine, e := account.New(account.Config{Network: f.mf.Network(3), Allocations: s3.AssetAllocations(), Signatures: &gcked.Verifier{}, Shard: shardaccount.Assembly{}.ChainConfig(f.mf, 3), Fees: shardaccount.ModelFees(s3)})
	if e != nil {
		t.Fatal(e)
	}
	members, e := poa.NewMembers(poa.MembersConfig{Members: s3.Validators()})
	if e != nil {
		t.Fatal(e)
	}
	rule, e := poa.New(poa.Config{GenesisTime: f.mf.GenesisTime, SlotSeconds: f.mf.SlotSeconds, PlaceholderBlocks: true}, poa.Deps{Members: members, Verifier: &gcked.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	choice, e := poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: &gcked.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	p, e := composed.New(composed.Config{Network: f.mf.Network(3), GenesisTime: f.mf.GenesisTime, StateCommitment: f.mf.StateCommitment, Shard: l3, Topology: topo}, engine, rule, choice)
	if e != nil {
		t.Fatalf("genesis under a topology: %v", e)
	}
	if _, e := p.Outputs(100, nil); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Outputs(101, nil); !errors.Is(e, shardcap.ErrUnavailable) {
		t.Fatalf("height beyond the horizon: %v", e)
	}

	// Neighbor verifier and sync of shard 3.
	raws := map[uint64][]byte{}
	_, envs, e := shard.Identities(f.mf)
	if e != nil {
		t.Fatal(e)
	}
	for id, env := range envs {
		raws[id] = env.Neighbor
	}
	s1, _ := f.mf.Shard(1)
	v, e := poa.NewNeighborVerifier(poa.NeighborVerifierConfig{GenesisTime: f.mf.GenesisTime, SlotSeconds: f.mf.SlotSeconds, Self: l3,
		Shards: []poa.NeighborShard{{Layout: layouts[1], Members: s1.Validators(), Genesis: raws[1], PlaceholderBlocks: true}}},
		poa.NeighborVerifierDeps{Verifier: &gcked.Verifier{}, Topology: topo})
	if e != nil {
		t.Fatal(e)
	}
	hub, _ := neighbor.NewHub(struct{}{}, struct{}{})
	svc, e := neighbor.NewService(neighbor.ServiceConfig{Layout: l3, Endpoints: map[string][]string{}}, neighbor.ServiceDeps{Verifier: v, Backend: backend.NewMemory(), Hub: hub, Topology: topo})
	if e != nil {
		t.Fatal(e)
	}
	if e := svc.Start(ctx); e != nil {
		t.Fatal(e)
	}
	defer svc.Stop(ctx)
	if _, e := v.Genesis(6); e == nil {
		t.Fatal("verifier knows shard 6 before its registration")
	}
	if _, e := f.create(10, 3, false); e != nil {
		t.Fatal(e)
	}
	regs := registrations(t, f.state)
	failure := errors.New("later participant failed")
	stop, err := topo.Subscribe(func(_ context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
		if len(u.Added) > 0 {
			if _, err := topo.Snapshot(151); !errors.Is(err, shardcap.ErrUnavailable) {
				t.Error("published candidate too soon")
			}
			if _, err := u.Snapshot(151); err != nil {
				t.Error(err)
			}
			if _, err := u.Snapshot(161); !errors.Is(err, shardcap.ErrUnavailable) {
				t.Error("candidate horizon bypassed")
			}
			candidate, err := v.CandidateVerifier(u)
			if err != nil {
				return nil, err
			}
			if _, err = candidate.Genesis(6); err != nil {
				return nil, err
			}
			if _, err = v.Genesis(6); err == nil {
				t.Error("candidate already live")
			}
			return nil, failure
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := topo.Advance(ctx, regs, 60); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	stop()
	if _, err = v.Genesis(6); err == nil || len(svc.Sync().Neighbors()) != 1 || topo.Manifest().Has(6) {
		t.Error("unpublished neighbor escaped preparation")
	}
	regs[0].ParentBlock = bytes.Repeat([]byte{99}, 32)
	if _, err := topo.Advance(ctx, regs, 60); err != nil {
		t.Fatalf("retry with new anchor: %v", err)
	}
	g, e := v.Genesis(6)
	if e != nil || g.Height != 0 || g.Shard != 6 {
		t.Fatalf("verifier genesis of 6: %+v %v", g, e)
	}
	if got := svc.Sync().Neighbors(); len(got) != 2 || got[1] != (neighbor.Peer{Shard: 6, Activation: regs[0].Activation}) {
		t.Fatalf("sync neighbors %v", got)
	}
	// The protocol's table now has the edge 3→6 from the computed activation slot.
	l, e := shardcap.At(l3, topo, regs[0].Activation)
	if e != nil {
		t.Fatal(e)
	}
	if edge := l.Edge(regs[0].Activation, shardcap.Left); edge.State != shardcap.Early || edge.Neighbor != 6 {
		t.Fatalf("edge at activation %+v", edge)
	}
	if edge := l.Edge(regs[0].Activation-1, shardcap.Left); edge.State != shardcap.Absent {
		t.Fatalf("edge before activation %+v", edge)
	}
	// Shard 6's references are unavailable (wait), never invalid, until its
	// chain joins the hub.
	if _, e := svc.Reference(ctx, 6, 151); !errors.Is(e, shardcap.ErrUnavailable) {
		t.Fatalf("reference to a shard without data: %v", e)
	}
}

// TestNestedGraphAssembles: the graph a full node assembles for an adopted
// shard type-checks and uses the node's own keystore and the lent topology.
func TestNestedGraphAssembles(t *testing.T) {
	f := newGrowFixture(t, false)
	if _, e := f.create(10, 3, false); e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	g, e := shard.NestedGraph(f.adopt(), 6, dir, shard.Endpoint{P2P: "/ip4/127.0.0.1/tcp/1", API: "127.0.0.1:2", Seeds: []string{}})
	if e != nil {
		t.Fatal(e)
	}
	if e := build.ValidatePlan(g, "node", reflect.TypeOf((*shard.ReadyNode)(nil)).Elem()); e != nil {
		t.Fatal(e)
	}
	keys := g["keys"].(map[string]any)["config"].(map[string]any)["directory"]
	ledger := g["backend"].(map[string]any)["config"].(map[string]any)["path"]
	if keys != filepath.Join(dir, "keys") || ledger != filepath.Join(dir, "shards", "6", "chain.db") {
		t.Fatalf("keys %v, ledger %v", keys, ledger)
	}
	for _, k := range []string{"topology", "neighbor-hub"} {
		if use := g[k].(map[string]any)["use"]; !strings.HasPrefix(use.(string), "shard/attached-") {
			t.Fatalf("%s is %v", k, use)
		}
	}
	if _, ok := g["producer"]; ok {
		t.Fatal("an adopted shard signs")
	}
	_ = os.Remove(dir)
}

// TestGatewayRoutesAdoptedShards: the gateway adds a route once a root node
// reports the shard adopted and served, never for one only registered.
func TestGatewayRoutesAdoptedShards(t *testing.T) {
	f := newGrowFixture(t, false)
	if _, e := f.create(10, 3, false); e != nil {
		t.Fatal(e)
	}
	regs := registrations(t, f.state)
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"shard":6,"path":"` + r.URL.Path + `"}`))
	}))
	defer child.Close()
	served := ""
	runtime := "starting"
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	root := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/node":
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			http.NotFound(w, r)
		case "/v1/shards/registry":
			_ = json.NewEncoder(w).Encode(map[string]any{"shards": regs})
		case "/v1/shards/topology":
			v := shard.TopologyView{Platform: shard.PlatformHex(f.mf), Shards: []shard.TopologyShard{{ID: 1, Initial: true}}}
			if served != "" && runtime != "missing" {
				slot := uint64(10)
				v.Shards = append(v.Shards, shard.TopologyShard{ID: 6, Activation: regs[0].Activation, ParentBlock: regs[0].ParentBlock, Registered: &slot, API: served, Runtime: runtime})
			}
			_ = json.NewEncoder(w).Encode(v)
		default:
			http.NotFound(w, r)
		}
	}))
	defer root.Close()
	g, e := gw.NewGateway(f.mf, [][]string{{root.URL}, {root.URL}, {root.URL}}, http.DefaultClient)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	// Registered but not adopted by any node: no route.
	if added, e := g.Refresh(ctx); len(added) != 0 || e != nil {
		t.Fatalf("route before adoption: %v %v", added, e)
	}
	served = "0.0.0.0:" + child.URL[strings.LastIndex(child.URL, ":")+1:]
	if added, err := g.Refresh(ctx); err != nil || len(added) != 0 {
		t.Fatalf("starting shard routed: %v %v", added, err)
	}
	runtime = "ready"
	// Pause a list request on the old snapshot while Refresh publishes shard 6.
	list := httptest.NewRecorder()
	done := make(chan struct{})
	handler := g.Handler()
	go func() {
		defer close(done)
		handler.ServeHTTP(list, httptest.NewRequest("GET", "/v1/shards", nil))
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("list returned before querying nodes")
	}
	added, e := g.Refresh(ctx)
	close(release)
	<-done
	var result struct {
		ShardCount int
		Shards     []query.ShardStatus
	}
	if err := json.Unmarshal(list.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ShardCount != 3 || len(result.Shards) != 3 {
		t.Errorf("mixed snapshot: shardCount=%d len(shards)=%d", result.ShardCount, len(result.Shards))
	}
	if e != nil || !slices.Equal(added, []uint64{6}) {
		t.Fatalf("refresh: %v %v", added, e)
	}
	tx := httptest.NewRecorder()
	handler.ServeHTTP(tx, httptest.NewRequest("GET", "/v1/transactions/"+strings.Repeat("ab", 32), nil))
	if tx.Code != http.StatusOK || tx.Header().Get("X-Shard") != "6" {
		t.Errorf("sparse lookup status=%d X-Shard=%q want 6", tx.Code, tx.Header().Get("X-Shard"))
	}
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shards/6/chain/head", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"path":"/v1/chain/head"`) {
		t.Fatalf("routed: %d %s", rec.Code, rec.Body)
	}
	if added, e := g.Refresh(ctx); len(added) != 0 || e != nil {
		t.Fatalf("repeat refresh: %v %v", added, e)
	}
	for _, state := range []string{"retrying", "configured", "starting", "ready", "missing", "ready"} {
		runtime = state
		if added, err := g.Refresh(ctx); err != nil || len(added) != 0 {
			t.Fatalf("refresh %s: %v %v", state, added, err)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shards/6/chain/head", nil))
		if (rec.Code == 200) != (state == "ready" || state == "configured") {
			t.Fatalf("runtime %s got %d", state, rec.Code)
		}
	}
}

func TestPendingGenesisLaunchSurvivesRestart(t *testing.T) {
	f := newGrowFixture(t, false)
	if _, err := f.create(10, 3, false); err != nil {
		t.Fatal(err)
	}
	regs := registrations(t, f.state)
	anchor := regs[0].ParentBlock
	regs[0].ParentBlock = nil
	file := filepath.Join(t.TempDir(), "topology.cbor")
	topo := newTopology(t, f.mf, file)
	ctx := context.Background()
	if added, err := topo.Advance(ctx, regs, 60); err != nil || len(added) != 0 {
		t.Fatalf("pending %v %v", added, err)
	}
	layouts, err := shard.Layouts(f.mf)
	if err != nil {
		t.Fatal(err)
	}
	slot := regs[0].Activation - f.mf.Delay()
	for i := 0; i < 2; i++ {
		if topo.Horizon() != regs[0].Activation-1 {
			t.Fatalf("horizon %d", topo.Horizon())
		}
		beyond(t, topo, regs[0].Activation)
		l, err := shardcap.At(layouts[1], topo, slot)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(l.Launches(slot), uint64(6)) || l.LaunchSlot(6) != regs[0].Activation || l.Genesis(6) != "" {
			t.Fatal("missing relay or premature genesis")
		}
		topo = newTopology(t, f.mf, file)
	}
	regs[0].ParentBlock = anchor
	if added, err := topo.Advance(ctx, regs, 60); err != nil || !slices.Equal(added, []uint64{6}) {
		t.Fatalf("resolve %v %v", added, err)
	}
	regs[0].ParentBlock = nil
	if _, err := topo.Advance(ctx, regs, 61); err != nil {
		t.Fatal(err)
	}
	again := newTopology(t, f.mf, file)
	l, err := shardcap.At(layouts[1], again, regs[0].Activation)
	if err != nil || l.Genesis(6) == "" || l.ParentBlock(6) != core.ID(anchor) {
		t.Fatalf("restored genesis: %v", err)
	}
}

func TestRequiredNeighborFailure(t *testing.T) {
	f := newGrowFixture(t, false)
	file := filepath.Join(t.TempDir(), "topology")
	topo := newTopology(t, f.mf, file)
	if _, err := f.create(10, 3, false); err != nil {
		t.Fatal(err)
	}
	regs := registrations(t, f.state)
	failure := errors.New("archive unavailable")
	fail := true
	cancel, err := topo.Subscribe(func(_ context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
		s := u.Added
		if len(s) > 0 && fail {
			return nil, failure
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if _, err = topo.Advance(t.Context(), regs, 50); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	for _, v := range []*shard.Topology{topo, newTopology(t, f.mf, file)} {
		if v.Horizon() != 100 || v.Manifest().Has(6) {
			t.Fatal("published failed adoption")
		}
	}
	fail = false
	if _, err = topo.Advance(t.Context(), regs, 50); err != nil || topo.Horizon() != 150 {
		t.Fatal(err)
	}
}

func TestCheckpointWriteFailureAndRetry(t *testing.T) {
	f := newGrowFixture(t, false)
	file := filepath.Join(t.TempDir(), "topology")
	topo := newTopology(t, f.mf, file)
	if _, err := topo.Advance(t.Context(), nil, 9); err != nil {
		t.Fatal(err)
	}
	if _, err := f.create(10, 3, false); err != nil {
		t.Fatal(err)
	}
	regs := registrations(t, f.state)
	var decisions []bool
	stop, err := topo.Subscribe(func(_ context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
		s := u.Added
		if len(s) > 0 {
			return func(commit bool) { decisions = append(decisions, commit) }, nil
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := os.Mkdir(file+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := topo.Advance(t.Context(), regs, 50); err == nil {
		t.Fatal("expected write failure")
	}
	for _, v := range []*shard.Topology{topo, newTopology(t, f.mf, file)} {
		cp := v.Checkpoint()
		if cp.RootFinal != 9 || cp.Horizon != 109 || cp.Manifest.Has(6) {
			t.Fatal("failed checkpoint visible")
		}
	}
	if err := os.Remove(file + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err := topo.Advance(t.Context(), regs, 50); err != nil {
		t.Fatal(err)
	}
	cp := newTopology(t, f.mf, file).Checkpoint()
	if cp.RootFinal != 50 || cp.Horizon != 150 || !cp.Manifest.Has(6) || !slices.Equal(decisions, []bool{false, true}) {
		t.Fatal("retry lost adoption")
	}
}

func TestNestedReadinessAfterBind(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	f := newGrowFixture(t, false)
	if _, err := f.create(10, 3, false); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, _, err := identityOf(t.Context(), dir, true); err != nil {
		t.Fatal(err)
	}
	topo := newTopology(t, f.mf, filepath.Join(dir, "topology"))
	if _, err := topo.Advance(t.Context(), registrations(t, f.state), 60); err != nil {
		t.Fatal(err)
	}
	hub, _ := neighbor.NewHub(struct{}{}, struct{}{})
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	for _, addr := range []string{occupied.Addr().String(), "127.0.0.1:0"} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		g, err := topo.NestedGraph(6, dir, shard.Endpoint{P2P: "/ip4/127.0.0.1/tcp/0", API: addr}, "")
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		rt, err := shard.OpenNested(ctx, g, shard.NestedDeps{Hub: hub, Topology: topo})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var events []bool
		err = rt.Use(ctx, func(n shard.ReadyNode) error {
			return n.RunReady(ctx, func(ok bool) {
				events = append(events, ok)
				if ok {
					cancel()
				}
			})
		})
		cancel()
		if closeErr := rt.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if addr == occupied.Addr().String() {
			if err == nil || !strings.Contains(err.Error(), "bind") || len(events) != 0 {
				t.Fatalf("occupied: %v %v", events, err)
			}
		} else if err != nil || !slices.Equal(events, []bool{true, false}) {
			t.Fatalf("free: %v %v", events, err)
		}
	}
}
