package shard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/model/system"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("shard/topology", NewTopology)
}

// TopologyConfig: the manifest the node was configured with (YAML) and the
// file that keeps adoptions across restarts.
type TopologyConfig struct {
	Manifest string `json:"manifest"`
	File     string `json:"file"`
}

// Topology is a full node's adopted platform view (root-management.md §3):
// the configured manifest grown by the registrations of finalized root
// blocks, and the horizon through which the activation table is certain,
// root finality + publicity. Every shard of the process reads its table from
// here; nothing past the horizon is built or judged. Adoptions persist in
// File, written before they take effect, so a restarted node validates its
// stored heads with the table it had (the root, which moves the horizon,
// may itself be among those heads).
type Topology struct {
	file      string
	platform  string
	publicity uint64
	mu        sync.RWMutex
	mf        *Manifest
	regs      []system.Registration // registration order: (Slot, ID)
	snapshot  *shardcap.TopologySnapshot
	specs     map[uint64]shardcap.Spec
	horizon   uint64
	watchers  []func(*shardcap.TopologySnapshot, []shardcap.Spec)
}

// topologyFile is the persisted adoption state.
type topologyFile struct {
	Platform      string                `json:"platform"`
	Horizon       uint64                `json:"horizon"`
	Registrations []system.Registration `json:"registrations"`
}

// NewTopology loads the manifest and any persisted adoption.
func NewTopology(c TopologyConfig, _ struct{}) (*Topology, error) {
	mf, e := Parse([]byte(c.Manifest))
	if e != nil {
		return nil, fmt.Errorf("topology: %w", e)
	}
	if c.File == "" {
		return nil, fmt.Errorf("topology: file required")
	}
	t := &Topology{file: c.File, platform: PlatformHex(mf), publicity: mf.Management.PublicitySlots, mf: mf}
	// Root finality starts at genesis (slot 0).
	t.horizon = horizon(0, t.publicity)
	data, e := os.ReadFile(c.File)
	switch {
	case errors.Is(e, os.ErrNotExist):
	case e != nil:
		return nil, fmt.Errorf("topology: %w", e)
	default:
		var f topologyFile
		if e := wirecodec.Unmarshal(data, &f); e != nil {
			return nil, fmt.Errorf("topology %s: %w", c.File, e)
		}
		if f.Platform != t.platform {
			return nil, fmt.Errorf("topology %s belongs to platform %s, not %s", c.File, f.Platform, t.platform)
		}
		t.horizon = max(t.horizon, f.Horizon)
		if t.mf, e = AdoptThrough(mf, f.Registrations, t.horizon); e != nil {
			return nil, fmt.Errorf("topology %s: %w", c.File, e)
		}
		t.regs = f.Registrations
	}
	var table map[uint64]shardcap.Chain
	if table, t.specs, e = identityTable(t.mf); e != nil {
		return nil, fmt.Errorf("topology: %w", e)
	}
	t.snapshot = shardcap.NewTopologySnapshot(table)
	return t, nil
}

func horizon(final, publicity uint64) uint64 {
	if final > math.MaxUint64-publicity {
		return math.MaxUint64
	}
	return final + publicity
}

// identityTable is the activation table of mf with genesis IDs and the
// neighbor identity of every created shard.
func identityTable(mf *Manifest) (map[uint64]shardcap.Chain, map[uint64]shardcap.Spec, error) {
	layouts, envs, e := Identities(mf)
	if e != nil {
		return nil, nil, e
	}
	table := map[uint64]shardcap.Chain{}
	for k, c := range layouts[1].Chains {
		table[k] = c
	}
	specs := map[uint64]shardcap.Spec{}
	for _, s := range mf.Shards {
		if s.Initial() {
			continue
		}
		raw, e := composed.EncodeNeighbor(envs[s.ID])
		if e != nil {
			return nil, nil, e
		}
		specs[s.ID] = shardcap.Spec{ID: s.ID, Activation: s.Activation, Genesis: raw, Members: s.Validators()}
	}
	return table, specs, nil
}

// Table returns a detached copy for management queries.
func (t *Topology) Table(slot uint64) (map[uint64]shardcap.Chain, error) {
	snap, err := t.Snapshot(slot)
	if err != nil {
		return nil, err
	}
	return snap.Copy(), nil
}
func (t *Topology) Snapshot(slot uint64) (*shardcap.TopologySnapshot, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if slot > t.horizon {
		return nil, shardcap.ErrBeyondHorizon(slot, t.horizon)
	}
	return t.snapshot, nil
}

// Watch implements cap/shard.Topology.
func (t *Topology) Watch(fn func(*shardcap.TopologySnapshot, []shardcap.Spec)) {
	t.mu.Lock()
	t.watchers = append(t.watchers, fn)
	table, specs := t.snapshot, t.sortedSpecs(nil)
	t.mu.Unlock()
	fn(table, specs)
}

func (t *Topology) sortedSpecs(only []uint64) []shardcap.Spec {
	var out []shardcap.Spec
	for id, s := range t.specs {
		if only == nil || slices.Contains(only, id) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b shardcap.Spec) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Horizon is the last slot through which the table is certain.
func (t *Topology) Horizon() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.horizon
}

// Manifest returns the adopted manifest (do not modify).
func (t *Topology) Manifest() *Manifest {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.mf
}

// Registrations returns the adopted registrations in registration order.
func (t *Topology) Registrations() []system.Registration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return slices.Clone(t.regs)
}

// Ordinal is shard id's position in registration order, from 0; false for
// initial shards and shards not (yet) registered on the finalized root.
func (t *Topology) Ordinal(id uint64) (int, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	i := slices.IndexFunc(t.regs, func(r system.Registration) bool { return r.ID == id })
	return i, i >= 0
}

// Advance adopts regs, the complete registry in the state of the root block
// finalized at slot final, and moves the horizon to final + publicity. The
// registry only grows; a registration that contradicts an adopted one, or a
// configured shard the finalized root does not list by the time the horizon
// reaches its activation, is an error and leaves
// the topology (and so every shard's progress past the horizon) unchanged.
// It returns the shards it added. Repeating a notification is a no-op.
func (t *Topology) Advance(ctx context.Context, regs []system.Registration, final uint64) ([]uint64, error) {
	t.mu.RLock()
	mf, old, oldHorizon := t.mf, t.regs, t.horizon
	t.mu.RUnlock()
	next := horizon(final, t.publicity)
	grown, e := AdoptThrough(mf, regs, max(next, oldHorizon))
	if e != nil {
		return nil, e
	}
	ordered := slices.Clone(regs)
	slices.SortFunc(ordered, func(a, b system.Registration) int {
		return cmp.Or(cmp.Compare(a.Slot, b.Slot), cmp.Compare(a.ID, b.ID))
	})
	// A finalized registry never loses or reorders entries.
	if len(ordered) < len(old) {
		return nil, fmt.Errorf("topology: finalized registry shrank from %d to %d shards", len(old), len(ordered))
	}
	for i := range old {
		if old[i].ID != ordered[i].ID || old[i].Slot != ordered[i].Slot || old[i].Activation != ordered[i].Activation {
			return nil, fmt.Errorf("topology: finalized registry changed adopted shard %d", old[i].ID)
		}
	}
	var added []uint64
	for _, s := range grown.Shards {
		if !mf.Has(s.ID) {
			added = append(added, s.ID)
		}
	}
	if len(added) == 0 && len(ordered) == len(old) && next <= oldHorizon {
		return nil, ctx.Err()
	}
	var table map[uint64]shardcap.Chain
	specs := t.specs
	if len(added) > 0 {
		if table, specs, e = identityTable(grown); e != nil {
			return nil, e
		}
		for id, c := range t.snapshot.Copy() {
			if table[id] != c {
				return nil, fmt.Errorf("topology: adopting %v changed shard %d's identity", added, id)
			}
		}
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	h := max(next, oldHorizon)
	if e := t.save(topologyFile{Platform: t.platform, Horizon: h, Registrations: ordered}); e != nil {
		return nil, e
	}
	// Watchers (neighbor verifiers and syncs) learn the new shards before
	// the horizon admits their activation slots.
	t.mu.Lock()
	t.mf, t.regs, t.specs = grown, ordered, specs
	if len(added) > 0 {
		t.snapshot = shardcap.NewTopologySnapshot(table)
	}
	snap := t.snapshot
	watchers := slices.Clone(t.watchers)
	newSpecs := t.sortedSpecs(added)
	t.mu.Unlock()
	if len(added) > 0 {
		for _, w := range watchers {
			w(snap, newSpecs)
		}
	}
	t.mu.Lock()
	t.horizon = max(t.horizon, h)
	t.mu.Unlock()
	return added, nil
}

func (t *Topology) save(f topologyFile) error {
	data, e := wirecodec.Marshal(f)
	if e != nil {
		return e
	}
	if e := os.MkdirAll(filepath.Dir(t.file), 0o755); e != nil {
		return e
	}
	tmp := t.file + ".tmp"
	fd, e := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if e != nil {
		return e
	}
	_, e = fd.Write(data)
	if e == nil {
		e = fd.Sync()
	}
	if ce := fd.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(tmp, t.file)
}

var _ shardcap.Topology = (*Topology)(nil)
