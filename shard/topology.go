package shard

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"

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
	file           string
	platform       string
	publicity      uint64
	mu             sync.RWMutex
	plan           *PlatformPlan
	regs           []shardcap.Registration // registration order: (Slot, ID)
	snapshot       *shardcap.TopologySnapshot
	specs          map[uint64]shardcap.Spec
	horizon        uint64
	version, final uint64
	update         sync.Mutex
	watchers       []*shardcap.PrepareNeighbors
}

// topologyFile is the persisted adoption state.
type topologyFile struct {
	Version       uint64                  `json:"version" cbor:"version"`
	RootFinal     uint64                  `json:"rootFinal" cbor:"rootFinal"`
	Platform      string                  `json:"platform"`
	Horizon       uint64                  `json:"horizon"`
	Registrations []shardcap.Registration `json:"registrations"`
}

// NewTopology loads the manifest and any persisted adoption.
func NewTopology(c TopologyConfig, _ struct{}) (*Topology, error) {
	mf, e := decodeManifest([]byte(c.Manifest))
	if e != nil {
		return nil, fmt.Errorf("topology: %w", e)
	}
	if c.File == "" {
		return nil, fmt.Errorf("topology: file required")
	}
	profile, e := resolveProfile(mf)
	if e != nil {
		return nil, e
	}
	profile.normalize(mf)
	if err := profile.validate(mf); err != nil {
		return nil, err
	}
	policy := profile.Registrations
	t := &Topology{file: c.File, platform: PlatformHex(mf), publicity: mf.Management.PublicitySlots}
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
		if f.Version == 0 {
			return nil, fmt.Errorf("topology %s: missing checkpoint generation", c.File)
		}
		if f.Platform != t.platform {
			return nil, fmt.Errorf("topology %s belongs to platform %s, not %s", c.File, f.Platform, t.platform)
		}
		if err := policy.validate(f.Registrations); err != nil {
			return nil, err
		}
		if err := policy.checkFinal(f.Registrations, f.RootFinal, t.publicity); err != nil {
			return nil, err
		}
		if policy.Order == RootExecution && f.Horizon > horizon(f.RootFinal, t.publicity) {
			return nil, fmt.Errorf("topology horizon exceeds root finality")
		}
		t.horizon = max(t.horizon, f.Horizon)
		if mf, e = profile.adopt(mf, f.Registrations, t.horizon); e != nil {
			return nil, fmt.Errorf("topology %s: %w", c.File, e)
		}
		t.regs = f.Registrations
		t.version, t.final = f.Version, f.RootFinal
	}
	if policy.Order == RootExecution {
		for _, s := range mf.Shards {
			if !s.Initial() && (s.Activation > t.horizon || !slices.ContainsFunc(t.regs, func(r shardcap.Registration) bool { return r.ID == s.ID && r.Sequence != 0 })) {
				return nil, fmt.Errorf("shard %d lacks installed registration", s.ID)
			}
		}
	}
	t.plan, e = profile.plan(mf)
	if e != nil {
		return nil, e
	}
	t.specs = t.plan.specs()
	t.snapshot = shardcap.NewTopologySnapshot(t.plan.base.Chains).WithScheduled(t.regs)
	return t, nil
}

func horizon(final, publicity uint64) uint64 {
	if final > math.MaxUint64-publicity {
		return math.MaxUint64
	}
	return final + publicity
}

func (plan *PlatformPlan) specs() map[uint64]shardcap.Spec {
	specs := map[uint64]shardcap.Spec{}
	for _, s := range plan.mf.Shards {
		if s.Initial() {
			continue
		}
		raw := bytes.Clone(plan.genesis[s.ID].Neighbor)
		specs[s.ID] = shardcap.Spec{ID: s.ID, Activation: s.Activation, Genesis: raw, Members: s.Validators()}
	}
	return specs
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
	if t.plan.profile.Registrations.Order == RootExecution {
		return t.snapshot.At(slot), nil
	}
	return t.snapshot, nil
}

// Subscribe serializes initial delivery and removal with adoption.
func (t *Topology) Subscribe(fn shardcap.PrepareNeighbors) (func(), error) {
	t.update.Lock()
	defer t.update.Unlock()
	if fn == nil {
		return nil, errors.New("nil topology participant")
	}
	finish, err := fn(context.Background(), &shardcap.NeighborUpdate{Table: t.snapshot, Horizon: t.horizon, Added: sortedSpecs(t.specs, nil)})
	if err != nil {
		return nil, err
	}
	if finish != nil {
		finish(true)
	}
	t.watchers = append(t.watchers, &fn)
	return func() {
		t.update.Lock()
		defer t.update.Unlock()
		t.watchers = slices.DeleteFunc(t.watchers, func(p *shardcap.PrepareNeighbors) bool { return p == &fn })
	}, nil
}

func sortedSpecs(specs map[uint64]shardcap.Spec, only []uint64) []shardcap.Spec {
	var out []shardcap.Spec
	for id, s := range specs {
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
func (t *Topology) RegistrationOrder() RegistrationOrder {
	return t.platformPlan().profile.Registrations.Order
}

func (t *Topology) Manifest() *Manifest { return t.platformPlan().mf }

func (t *Topology) platformPlan() *PlatformPlan {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.plan
}

// Registrations returns the adopted registrations in registration order.
func (t *Topology) Registrations() []shardcap.Registration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.registrations()
}

func (t *Topology) registrations() []shardcap.Registration {
	regs := slices.Clone(t.regs)
	for i := range regs {
		regs[i].AnchorRoster = bytes.Clone(regs[i].AnchorRoster)
		regs[i].Tx = bytes.Clone(regs[i].Tx)
		regs[i].ParentBlock = bytes.Clone(regs[i].ParentBlock)
	}
	return regs
}

// Ordinal is shard id's position in registration order, from 0; false for
// initial shards and shards not (yet) registered on the finalized root.
func (t *Topology) Ordinal(id uint64) (int, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	i := slices.IndexFunc(t.regs, func(r shardcap.Registration) bool { return r.ID == id })
	return i, i >= 0
}

// Advance adopts regs, the complete registry in the state of the root block
// finalized at slot final, and moves the horizon up to final + publicity,
// capped before the first unresolved genesis. The
// registry only grows; a registration that contradicts an adopted one, or a
// configured shard the finalized root does not list by the time the horizon
// reaches its activation, is an error and leaves
// the topology (and so every shard's progress past the horizon) unchanged.
// It returns the shards it added. Repeating a notification is a no-op.
func (t *Topology) Advance(ctx context.Context, regs []shardcap.Registration, final uint64) ([]uint64, error) {
	t.update.Lock()
	defer t.update.Unlock()
	t.mu.RLock()
	plan, old, oldHorizon, specs := t.plan, t.regs, t.horizon, t.specs
	mf := plan.mf
	t.mu.RUnlock()
	next := horizon(final, t.publicity)
	// A confirmed registration schedules relays immediately, even while
	// its parent block is still in the future. No shard crosses H before
	// the anchored genesis and the neighbor watchers are ready.
	policy := plan.profile.Registrations
	if err := policy.validate(regs); err != nil {
		return nil, err
	}
	if err := policy.checkFinal(regs, final, t.publicity); err != nil {
		return nil, err
	}
	for _, r := range regs {
		if !mf.Has(r.ID) && len(r.ParentBlock) == 0 {
			if r.Activation <= oldHorizon {
				return nil, fmt.Errorf("missing parent block for shard %d inside published horizon", r.ID)
			}
			next = min(next, r.Activation-1)
		}
	}
	// Never expose a partial activation group or bypass an earlier gap.
	if policy.Order == RootExecution {
		regs = slices.Clone(regs)
		for i, r := range regs {
			if r.Activation > next && !mf.Has(r.ID) {
				regs[i].AnchorRoster = nil
				regs[i].ParentBlock = nil
			}
		}
	}
	grown, e := plan.profile.adopt(mf, regs, max(next, oldHorizon))
	if e != nil {
		return nil, e
	}
	ordered := slices.Clone(regs)
	// Raw registry reads omit the locally resolved parent. Keep the anchor
	// in the checkpoint even when no new genesis was built this round.
	for i, r := range ordered {
		ordered[i].AnchorRoster = bytes.Clone(r.AnchorRoster)
		ordered[i].Tx = bytes.Clone(r.Tx)
		if s, err := grown.Shard(r.ID); err == nil {
			ordered[i].ParentBlock = bytes.Clone(s.ParentBlock)
		}
	}
	slices.SortFunc(ordered, func(a, b shardcap.Registration) int {
		return cmp.Or(cmp.Compare(a.Sequence, b.Sequence), cmp.Compare(a.Slot, b.Slot), cmp.Compare(a.ID, b.ID))
	})
	// A finalized registry never loses or reorders entries.
	if len(ordered) < len(old) {
		return nil, fmt.Errorf("topology: finalized registry shrank from %d to %d shards", len(old), len(ordered))
	}
	for i := range old {
		if old[i].Sequence != ordered[i].Sequence || old[i].Sequence != 0 && (old[i].Requester != ordered[i].Requester || old[i].Burned.Cmp(ordered[i].Burned) != 0 || !bytes.Equal(old[i].Tx, ordered[i].Tx)) || old[i].ID != ordered[i].ID || old[i].Slot != ordered[i].Slot || old[i].Activation != ordered[i].Activation {
			return nil, fmt.Errorf("topology: finalized registry changed adopted shard %d", old[i].ID)
		}
	}
	var added []uint64
	for _, s := range grown.Shards {
		if !mf.Has(s.ID) {
			added = append(added, s.ID)
		}
	}
	if len(added) == 0 && len(ordered) == len(old) && next <= oldHorizon && final <= t.final {
		return nil, ctx.Err()
	}
	if len(added) > 0 {
		prev := plan
		plan, e = prev.profile.plan(grown)
		if e != nil {
			return nil, e
		}
		for id, c := range prev.base.Chains {
			if plan.base.Chains[id] != c {
				return nil, fmt.Errorf("topology: adopting %v changed shard %d's identity", added, id)
			}
		}
		specs = plan.specs()
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	h := max(next, oldHorizon)
	snap := t.snapshot
	if len(added) > 0 || len(ordered) != len(old) {
		snap = shardcap.NewTopologySnapshot(plan.base.Chains).WithScheduled(ordered)
	}
	var finishes []func(bool)
	defer func() {
		for i := len(finishes) - 1; i >= 0; i-- {
			finishes[i](false)
		}
	}()
	if len(added) > 0 {
		update := &shardcap.NeighborUpdate{Table: snap, Horizon: h, Added: sortedSpecs(specs, added)}
		for _, w := range t.watchers {
			finish, err := (*w)(ctx, update)
			if err != nil {
				return nil, fmt.Errorf("prepare neighbors: %w", err)
			}
			if finish != nil {
				finishes = append(finishes, finish)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	final = max(final, t.final)
	if e := t.save(topologyFile{Version: t.version + 1, RootFinal: final, Platform: t.platform, Horizon: h, Registrations: ordered}); e != nil {
		return nil, e
	}
	// Publish dependencies before consumers, then admit the new slots.
	for _, finish := range finishes {
		finish(true)
	}
	finishes = nil
	t.mu.Lock()
	t.plan, t.regs, t.specs, t.snapshot = plan, ordered, specs, snap
	t.horizon, t.final = h, final
	t.version++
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

// Checkpoint contains one published generation. Manifest and Snapshot are immutable.
type Checkpoint struct {
	Manifest                    *Manifest
	Snapshot                    *shardcap.TopologySnapshot
	Registrations               []shardcap.Registration
	Version, RootFinal, Horizon uint64
}

func (t *Topology) Checkpoint() Checkpoint {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return Checkpoint{Manifest: t.plan.mf, Snapshot: t.snapshot, Registrations: t.registrations(), Version: t.version, RootFinal: t.final, Horizon: t.horizon}
}
