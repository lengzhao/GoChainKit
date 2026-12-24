package shard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lengzhao/GoChainKit/cap/capability"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"

	"github.com/lengzhao/pluginkit/build"
)

// NestedDeps are borrowed for the child runtime's lifetime. Adapters expose
// only these interfaces so closing the child cannot close a parent service.
type NestedDeps struct {
	Hub      shardcap.NeighborHub
	Topology shardcap.Topology
}

type parentKey struct{}

func (d NestedDeps) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, parentKey{}, d)
}

// OpenNested binds the parent only during PluginKit's managed preparation.
// Prepare runs before dependent constructors. Plain Build lacks that phase.
func OpenNested(ctx context.Context, graph map[string]any, d NestedDeps) (*build.Runtime[ReadyNode], error) {
	return build.Open[ReadyNode](d.context(ctx), graph, "node")
}

type parentHub struct {
	shardcap.NeighborHub
	chaincap.BranchGroup
	consensuscap.SealGuard
}
type authorityHub struct {
	*parentHub
	chaincap.ReferenceChecker
	shardcap.FinalizedRosterReader
}

func attachedAuthorityHub(struct{}, struct{}) (*authorityHub, error) {
	return &authorityHub{parentHub: new(parentHub)}, nil
}
func (h *authorityHub) Prepare(ctx context.Context) error {
	if err := h.parentHub.Prepare(ctx); err != nil {
		return err
	}
	var ok bool
	h.ReferenceChecker, ok = h.NeighborHub.(chaincap.ReferenceChecker)
	if !ok {
		return errors.New("C1 requires parent reference checker")
	}
	h.FinalizedRosterReader, ok = h.NeighborHub.(shardcap.FinalizedRosterReader)
	if !ok {
		return errors.New("C1 requires parent roster reader")
	}
	return nil
}

type parentTopology struct{ shardcap.Topology }

func attachedHub(struct{}, struct{}) (*parentHub, error)           { return new(parentHub), nil }
func attachedTopology(struct{}, struct{}) (*parentTopology, error) { return new(parentTopology), nil }

func (h *parentHub) Prepare(ctx context.Context) error {
	d, _ := ctx.Value(parentKey{}).(NestedDeps)
	if capability.IsNil(d.Hub) {
		return errors.New("nested shard needs parent hub")
	}
	h.NeighborHub = d.Hub
	group, ok := d.Hub.(chaincap.BranchGroup)
	if !ok {
		return errors.New("nested shard needs linked branch coordination")
	}
	h.BranchGroup = group
	guard, ok := d.Hub.(consensuscap.SealGuard)
	if !ok {
		return errors.New("nested shard needs proposal guard")
	}
	h.SealGuard = guard
	return nil
}

func (t *parentTopology) Prepare(ctx context.Context) error {
	d, _ := ctx.Value(parentKey{}).(NestedDeps)
	if capability.IsNil(d.Topology) {
		return errors.New("nested shard needs parent topology")
	}
	t.Topology = d.Topology
	return nil
}

// NestedGraph is the graph of shard id adopted at run time on a
// full-verification node whose own directory is dir: the shard follows
// (never signs) with its ledger in dir/shards/<id>, the node's own keystore
// and p2p identity, and the process topology and hub provided by OpenNested.
func NestedGraph(mf *Manifest, id uint64, dir string, ep Endpoint) (map[string]any, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, e
	}
	return plan.nestedGraph(id, dir, ep, "")
}

func (plan *PlatformPlan) nestedGraph(id uint64, dir string, ep Endpoint, member string) (map[string]any, error) {
	sdir := filepath.Join(dir, "shards", fmt.Sprint(id))
	scope := GraphScope{profile: plan.profile}
	s, err := plan.mf.Shard(id)
	if err != nil {
		return nil, err
	}
	if !Governed(plan.mf) && !listed(s, member) {
		member = ""
	}
	p, e := scope.shardGraph(plan.mf, id, member, sdir, ep)
	if e != nil {
		return nil, e
	}
	if e := scope.neighborGraph(p, plan, id, sdir, nil, nil, true); e != nil {
		return nil, e
	}
	for name, v := range plan.profile.Plugins.processPlugins(dir, member != "") {
		p[name] = v
	}
	p["neighbor-hub"] = plugin("shard/attached-hub", nil, nil)
	if plan.mf.Profile == C1Profile {
		p["neighbor-hub"] = plugin("shard/attached-authority-hub", nil, nil)
	}
	p["topology"] = plugin("shard/attached-topology", nil, nil)
	// The same plain JSON shapes a node config decodes to.
	raw, e := json.Marshal(p)
	if e != nil {
		return nil, e
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	err = dec.Decode(&out)
	return out, err
}
