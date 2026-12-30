package shard

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit/build"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

func TestActivationGroup(t *testing.T) {
	m := sample(1, 21)
	m.Management.PublicitySlots = 24
	m.DelaySeconds = 120
	m.Profile = "account-batchbft"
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
	anchor := bytes.Repeat([]byte{42}, 32)
	regs := []shardcap.Registration{{Sequence: 1, ID: 3, Parent: 1, Slot: 23, Activation: 180, ParentBlock: anchor}, {Sequence: 2, ID: 2, Parent: 1, Slot: 23, Activation: 180}}
	regs[0].AnchorRoster = shardcap.AppendMembers(nil, m.Shards[0].Validators())
	hub := &lateRoster{anchor: core.ID(anchor), roster: regs[0].AnchorRoster}
	reads := 0
	x := &Expander{d: ExpanderDeps{Root: &testRoot{}, Topology: topo, Hub: hub, Registry: func(context.Context, core.StateReader) ([]shardcap.Registration, error) {
		reads++
		return append([]shardcap.Registration(nil), regs...), nil
	}}}
	for _, f := range []uint64{23, 143, 167} {
		ids, err := x.Observe(t.Context(), f, "confirmed")
		if err != nil || len(ids) != 0 || topo.Manifest().Has(3) || topo.Horizon() != min(f+24, 179) {
			t.Fatalf("F%d %v %v horizon %d", f, ids, err, topo.Horizon())
		}
	}
	regs[1].ParentBlock = anchor
	regs[1].AnchorRoster = regs[0].AnchorRoster
	hub.err = errors.Join(chain.ErrDependency, core.ErrConflict)
	if _, err = x.Observe(t.Context(), 167, "confirmed"); !errors.Is(err, core.ErrConflict) {
		t.Fatal("lost mixed failure", err)
	}
	hub.err = nil
	ids, err := x.Observe(t.Context(), 167, "confirmed")
	if reads != 3 {
		t.Fatal("reloaded unchanged root", reads)
	}
	if err != nil || len(ids) != 2 {
		t.Fatal(ids, err)
	}
	for range 2 {
		old, err := topo.Table(179)
		if err != nil || len(old) != 1 {
			t.Fatal(old, err)
		}
		active, err := topo.Table(180)
		if err != nil || len(active) != 3 || topo.Registrations()[0].ID != 3 {
			t.Fatal(active, err)
		}
		topo, err = NewTopology(cfg, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
	}

	// A child of the dynamic shard must be anchored at its local h120.
	regs = append(regs, shardcap.Registration{Sequence: 3, ID: 4, Parent: 2, Slot: 175, Activation: 360, ParentBlock: anchor, AnchorRoster: regs[0].AnchorRoster})
	ids, err = topo.Advance(t.Context(), regs, 359)
	if err != nil || len(ids) != 1 || ids[0] != 4 {
		t.Fatal(ids, err)
	}
	graph, err := topo.NestedGraph(4, t.TempDir(), Endpoint{}, "")
	if err != nil {
		t.Fatal(err)
	}
	type genesisProtocol interface {
		Genesis(context.Context) (core.Block, map[string][]byte, error)
		DecisionVerifier() chain.DecisionVerifier
	}
	bind := func(h shardcap.NeighborHub) error {
		ctx := NestedDeps{Hub: h, Topology: topo}.context(t.Context())
		return build.WithRoot[genesisProtocol](ctx, graph, "protocol", func(ctx context.Context, p genesisProtocol) error {
			g, _, err := p.Genesis(ctx)
			if err != nil {
				return err
			}
			if p.DecisionVerifier() == nil || g.ID() != topo.Checkpoint().Snapshot.Copy()[4].Genesis {
				t.Fatal("nested genesis differs from offline genesis")
			}
			return nil
		})
	}
	if err := bind(new(borrowedHub)); err == nil {
		t.Fatal("accepted missing authority capability")
	}
	if err := bind(new(authorizedTestHub)); err != nil {
		t.Fatal(err)
	}
	if len(topo.watchers) != 0 {
		t.Fatal("leaked subscriptions")
	}
	before := topo.Checkpoint()
	regs[2].AnchorRoster = append(bytes.Clone(regs[2].AnchorRoster), 1)
	if _, err = topo.Advance(t.Context(), regs, 383); err == nil || before.Version != topo.Checkpoint().Version {
		t.Fatal("trailing roster changed topology")
	}
}

type authorizedTestHub struct {
	borrowedHub
	chain.ReferenceChecker
	shardcap.FinalizedRosterReader
}

type lateRoster struct {
	shardcap.NeighborHub
	anchor core.ID
	roster []byte
	calls  int
	err    error
}

func (h *lateRoster) FinalizedRoster(_ context.Context, id, height uint64) (core.ID, []byte, error) {
	h.calls++
	if id != 1 || height != 120 {
		return "", nil, core.ErrConflict
	}
	if h.calls == 2 {
		return "", nil, shardcap.ErrUnavailable
	}
	return h.anchor, h.roster, h.err
}

// A new parent needs two startup windows plus one reference delay.
func TestProfileHandoffDelay(t *testing.T) {
	m := sample(1, 21)
	m.Profile = "account-batchbft"
	m.DelaySeconds = 150
	m.Election = &Election{Seats: 21, MinSelfStake: m.Management.CreateFee, RootMinSelfStake: m.Management.CreateFee}
	m.Normalize()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	anchor := bytes.Repeat([]byte{42}, 32)
	roster := shardcap.AppendMembers(nil, m.Shards[0].Validators())
	regs := []shardcap.Registration{
		{Sequence: 1, ID: 2, Parent: 1, Activation: 300, ParentBlock: anchor, AnchorRoster: roster},
		{Sequence: 2, ID: 4, Parent: 2, Activation: 300 + 3*m.Delay() - 1, ParentBlock: anchor, AnchorRoster: roster},
	}
	if _, err := Adopt(m, regs); err == nil {
		t.Fatal("accepted child before parent completed startup")
	}
	regs[1].Activation++
	if _, err := Adopt(m, regs); err != nil {
		t.Fatal(err)
	}
	regs[0].Sequence = 0
	if _, err := Adopt(m, regs[:1]); err == nil {
		t.Fatal("accepted unordered registration")
	}
}

func TestProfileResourceOrder(t *testing.T) {
	m := sample(1, 21)
	m.Profile = "account-batchbft"
	m.Election = &Election{Seats: 21, MinSelfStake: m.Management.CreateFee, RootMinSelfStake: m.Management.CreateFee}
	m.Normalize()
	plan, err := BuildPlatformPlan(m)
	if err != nil {
		t.Fatal(err)
	}
	graph, err := plan.graph(1, "s0-v00", Node{Directory: "node", Verify: VerifyFull})
	if err != nil {
		t.Fatal(err)
	}
	pre := ShardPrefix(1)
	deps := graph[pre+"node"].(map[string]any)["deps"].(map[string]any)
	resources := deps["resources"].([]string)
	want := []string{"expander", pre + "ledger", pre + "neighbors", pre + "members-binding", pre + "pool", pre + "network", pre + "router", pre + "finalizer", pre + "api"}
	if !slices.Equal(resources, want) || !slices.Contains(deps["workers"].([]string), pre+"finalizer") {
		t.Fatal(deps)
	}
}
