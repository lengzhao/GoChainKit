package shard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/startup"
	"github.com/lengzhao/GoChainKit/core"

	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("shard/expander", NewExpander)
	pluginkit.Register("shard/attached-hub", attachedHub)
	pluginkit.Register("shard/attached-authority-hub", attachedAuthorityHub)
	pluginkit.Register("shard/attached-topology", attachedTopology)
}

// ExpanderConfig: the node directory, the API address of every shard the
// configured graph runs (decimal ID → host:port) and the expansion ports.
type ExpanderConfig struct {
	Member    string            `json:"member,omitempty"`
	Directory string            `json:"directory"`
	Endpoints map[string]string `json:"endpoints"`
	Expand    Expand            `json:"expand"`
	// Interval between root finality checks; default 500ms.
	Interval string `json:"interval,omitempty"`
}

// RootProtocol supplies confirmation progress for the expander's ledger.
type RootProtocol interface {
	core.ProtocolBound
	shardcap.ConfirmationProvider
}

// ExpansionTopology supplies the adopted view and builds the graph for a
// newly activated shard using the same plan that produced its genesis.
type ExpansionTopology interface {
	shardcap.Topology
	Advance(context.Context, []shardcap.Registration, uint64) ([]uint64, error)
	Horizon() uint64
	Manifest() *Manifest
	RegistrationOrder() RegistrationOrder
	Registrations() []shardcap.Registration
	Checkpoint() Checkpoint
	NestedGraph(uint64, string, Endpoint, string) (map[string]any, error)
}

func (t *Topology) NestedGraph(id uint64, dir string, ep Endpoint, member string) (map[string]any, error) {
	return t.platformPlan().nestedGraph(id, dir, ep, member)
}

// ExpanderDeps: the topology it grows, the root chain it reads finality and
// registrations from, and the process hub new shards join.
type ExpanderDeps struct {
	Registry shardcap.RegistryReader `json:"registry"`
	Topology ExpansionTopology       `json:"topology"`
	Root     core.LedgerReader       `json:"root"`
	Protocol RootProtocol            `json:"protocol"`
	Hub      shardcap.NeighborHub    `json:"hub"`
}

// Expander adopts the root management contract's registrations once their
// root block is final and runs the shards they create in this process,
// beside the running ones (root-management.md §3). It never stops or
// rebuilds a running shard. A failed adoption leaves the horizon where it
// was, so no shard builds or accepts a block past it; a shard that fails to
// start is retried and its neighbors wait for its data.
type Expander struct {
	confirmed shardcap.ConfirmationReader
	cfg       ExpanderConfig
	d         ExpanderDeps

	interval time.Duration
	static   map[uint64]bool

	observe      sync.Mutex
	mu           sync.Mutex
	final        uint64 // last root finalized slot adopted
	adopted      bool
	lastErr      string
	children     *supervisor
	stopChildren context.CancelFunc
	startup      context.Context
}

func NewExpander(c ExpanderConfig, d ExpanderDeps) (*Expander, error) {
	if capability.IsNil(d.Topology) || capability.IsNil(d.Root) || capability.IsNil(d.Protocol) || capability.IsNil(d.Hub) {
		return nil, fmt.Errorf("shard expander: topology, root ledger, root protocol and hub required")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), d.Root); e != nil {
		return nil, e
	}
	iv := 500 * time.Millisecond
	if c.Interval != "" {
		var e error
		if iv, e = time.ParseDuration(c.Interval); e != nil || iv <= 0 {
			return nil, fmt.Errorf("shard expander: invalid interval %q", c.Interval)
		}
	}
	if protocol, ok := d.Protocol.(interface{ DecisionVerifier() chain.DecisionVerifier }); ok && protocol.DecisionVerifier() != nil {
		if _, ok := d.Hub.(shardcap.FinalizedRosterReader); !ok {
			return nil, fmt.Errorf("missing installed roster reader")
		}
	}
	if d.Registry == nil {
		return nil, fmt.Errorf("shard expander: registry reader required")
	}
	confirmed, err := d.Protocol.NewConfirmationReader(d.Root)
	if err != nil {
		return nil, fmt.Errorf("shard expander: %w", err)
	}
	if confirmed == nil {
		return nil, fmt.Errorf("shard expander: missing confirmation reader")
	}
	x := &Expander{confirmed: confirmed, cfg: c, d: d, interval: iv, static: map[uint64]bool{}}
	x.children = newSupervisor(c.Expand, x.launch)
	for k := range c.Endpoints {
		id, e := strconv.ParseUint(k, 10, 64)
		if e != nil {
			return nil, fmt.Errorf("shard expander: endpoint key %q", k)
		}
		x.static[id] = true
	}
	return x, nil
}

func (x *Expander) Protocol() core.ProtocolDescriptor { return x.d.Protocol.Protocol() }
func (x *Expander) LedgerID() *core.LedgerIdentity    { return x.d.Root.LedgerID() }

// Start launches already adopted shards before the root ledger joins.
// Fresh registrations are still handled by the normal worker loop.
func (x *Expander) Start(ctx context.Context) error {
	x.startup = ctx
	cp := x.d.Topology.Checkpoint()
	var ids []uint64
	for k, r := range cp.Registrations {
		if x.static[r.ID] || !cp.Manifest.Has(r.ID) {
			continue
		}
		if _, err := x.children.endpoint(k); err != nil {
			return fmt.Errorf("restore shard %d: %w", r.ID, err)
		}
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	hub, ok := x.d.Hub.(interface{ ExpectShards([]uint64) func(error) })
	if !ok {
		return errors.New("checkpoint recovery requires a coordinated hub")
	}
	gate := startup.From(ctx)
	if gate != nil {
		gate.Reserve(len(ids))
	}
	abort := hub.ExpectShards(ids)
	launch := x.children.launch
	x.children.launch = func(ctx context.Context, id uint64, ep Endpoint, ready func(bool)) error {
		err := launch(ctx, id, ep, ready)
		if ctx.Err() == nil {
			if err == nil {
				err = errors.New("child stopped during startup")
			}
			failure := fmt.Errorf("restore shard %d: %w", id, err)
			if gate != nil {
				gate.Fail(failure)
			}
			abort(failure)
		}
		return err
	}
	run, cancel := context.WithCancel(ctx)
	x.stopChildren = cancel
	x.ensureChildren(run, cp)
	return nil
}

// PreReady rechecks the persisted prefix against the installed root after
// linked ledgers join. The topology file alone cannot authorize a restart.
func (x *Expander) PreReady() error {
	cp := x.d.Topology.Checkpoint()
	if x.d.Topology.RegistrationOrder() != RootExecution {
		return nil
	}
	final, id, err := x.rootFinal(x.startup)
	if err != nil {
		return err
	}
	if final < cp.RootFinal || cp.Horizon > horizon(final, cp.Manifest.Management.PublicitySlots) {
		return core.ErrConflict
	}
	_, err = x.Observe(x.startup, final, id)
	return err
}

func (x *Expander) Stop(context.Context) error {
	if x.stopChildren != nil {
		x.stopChildren()
	}
	return x.children.wait()
}

// Run checks root finality every interval until ctx ends, then waits for
// the shards it started.
func (x *Expander) Run(ctx context.Context) error {
	t := time.NewTicker(x.interval)
	defer t.Stop()
	for {
		x.step(ctx)
		select {
		case <-ctx.Done():
			return x.Stop(ctx)
		case <-t.C:
		}
	}
}

// rootFinal returns the root's finalized checkpoint on the local head.
func (x *Expander) rootFinal(ctx context.Context) (uint64, core.ID, error) {
	head, e := x.d.Root.Head(ctx)
	if e != nil {
		return 0, "", e
	}
	return x.confirmed(ctx, head)
}

// Observe adopts the registry of the root block finalized at slot final
// (id) into the topology. Repeated or older notifications are no-ops.
func (x *Expander) Observe(ctx context.Context, final uint64, id core.ID) ([]uint64, error) {
	x.observe.Lock()
	defer x.observe.Unlock()
	last := x.final
	done := x.adopted && final <= last
	if done {
		// Parent execution can catch up without a new root confirmation.
		regs := x.d.Topology.Registrations()
		if !slices.ContainsFunc(regs, func(r shardcap.Registration) bool { return len(r.ParentBlock) == 0 }) {
			return nil, nil
		}
		return x.resolve(ctx, regs, last)
	}
	snap, e := x.d.Root.Snapshot(ctx, id)
	if e != nil {
		return nil, e
	}
	regs, e := x.d.Registry(ctx, snap)
	if ce := snap.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return nil, e
	}
	added, e := x.resolve(ctx, regs, final)
	if e != nil {
		return nil, e
	}
	x.final, x.adopted = final, true
	return added, nil
}

// resolve uses only the fully executed local canonical chain. Slot H-K
// is global, whereas LocalCandidate takes a height relative to the parent.
func (x *Expander) resolve(ctx context.Context, regs []shardcap.Registration, final uint64) ([]uint64, error) {
	mf := x.d.Topology.Manifest()
	k := mf.Delay()
	order := x.d.Topology.RegistrationOrder()
	for i, r := range regs {
		if err := order.checkVersion(r); err != nil {
			return nil, err
		}
		if order == RootExecution {
			source, ok := x.d.Hub.(shardcap.FinalizedRosterReader)
			if !ok {
				return nil, fmt.Errorf("missing finalized parent roster reader")
			}
			regs[i].ParentBlock = nil
			regs[i].AnchorRoster = nil
			if r.Activation > horizon(final, mf.Management.PublicitySlots) {
				if mf.Has(r.ID) {
					return nil, core.ErrConflict
				}
				continue
			}
			parent, err := mf.Shard(r.ID >> 1)
			if err != nil {
				continue
			}
			if k == 0 || r.Activation < k || r.Activation-k < parent.Activation {
				return nil, core.ErrConflict
			}
			id, roster, err := source.FinalizedRoster(ctx, parent.ID, r.Activation-k-parent.Activation)
			if replication.OnlyExpected(err, func(e error) bool { return e == chain.ErrDependency }) {
				if mf.Has(r.ID) {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			if len(id) != 32 || len(roster) == 0 {
				return nil, core.ErrConflict
			}
			regs[i].ParentBlock = []byte(id)
			regs[i].AnchorRoster = roster
			continue
		}
		if known, err := mf.Shard(r.ID); err == nil {
			regs[i].ParentBlock = slices.Clone([]byte(known.ParentBlock))
			continue
		}
		regs[i].ParentBlock = nil
		parent, err := mf.Shard(r.ID >> 1)
		if err != nil {
			continue
		}
		if r.Activation < k || r.Activation-k < parent.Activation {
			return nil, fmt.Errorf("invalid parent slot of shard %d", r.ID)
		}
		height := r.Activation - k - parent.Activation
		chain, err := x.d.Hub.Lookup(parent.ID)
		if errors.Is(err, shardcap.ErrUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		c, err := chain.LocalCandidate(ctx, height)
		if errors.Is(err, shardcap.ErrUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(c.IDs) == 0 || c.HeadHeight < height {
			continue
		}
		if c.Height != height || len(c.IDs[0]) != shardcap.HashSize {
			return nil, fmt.Errorf("invalid canonical parent at %d/%d", parent.ID, height)
		}
		regs[i].ParentBlock = []byte(c.IDs[0])
	}
	return x.d.Topology.Advance(ctx, regs, final)
}

func (x *Expander) step(ctx context.Context) {
	final, id, e := x.rootFinal(ctx)
	if e == nil {
		var added []uint64
		if added, e = x.Observe(ctx, final, id); e == nil && len(added) > 0 {
			slog.Info("shard topology adopted", "shards", added, "rootFinal", final, "horizon", x.d.Topology.Horizon())
		}
	}
	x.report(e)
	x.ensureChildren(ctx, x.d.Topology.Checkpoint())
}

func (x *Expander) ensureChildren(ctx context.Context, cp Checkpoint) {
	// Keep unresolved registrations in the ordinal sequence so that resolving
	// an earlier anchor never shifts the ports of an already running child.
	for k, r := range cp.Registrations {
		if !x.static[r.ID] && cp.Manifest.Has(r.ID) {
			x.children.ensure(ctx, r.ID, k)
		}
	}
}

// report logs an adoption error once per distinct message.
func (x *Expander) report(e error) {
	msg := ""
	if e != nil && !pureChildCancellation(e) {
		msg = e.Error()
	}
	x.mu.Lock()
	changed := msg != x.lastErr
	x.lastErr = msg
	x.mu.Unlock()
	if changed && msg != "" {
		slog.Error("shard topology not advanced; shards wait at the horizon", "error", msg, "horizon", x.d.Topology.Horizon())
	}
}

// ReadyNode must report true only after successful resource startup,
// then false before shutdown. Dynamic routes depend on this capability.
type ReadyNode interface {
	core.Node
	RunReady(context.Context, func(bool)) error
}

func (x *Expander) launch(ctx context.Context, id uint64, ep Endpoint, ready func(bool)) error {
	g, e := x.d.Topology.NestedGraph(id, x.cfg.Directory, ep, x.cfg.Member)
	if e != nil {
		return e
	}
	rt, e := OpenNested(ctx, g, NestedDeps{Hub: x.d.Hub, Topology: x.d.Topology})
	if e != nil {
		return e
	}
	e = rt.Use(ctx, func(node ReadyNode) error {
		return node.RunReady(ctx, func(ok bool) {
			ready(ok)
			if ok {
				slog.Info("adopted shard ready", "shard", id, "p2p", ep.P2P, "api", ep.API)
			}
		})
	})
	return errors.Join(e, rt.Close())
}
