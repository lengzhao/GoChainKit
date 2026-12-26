package batchbft

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

const cursorNS = "batchbft/active"

// HostDeps uses the ledger's creation transaction as the sole bootstrap signal.
type HostDeps struct {
	Protocol BatchProtocol `json:"protocol"`
	Ledger   interface {
		CandidateLedger
		FreshLedger() bool
	} `json:"ledger"`
	Importer BlockInstaller                      `json:"importer"`
	Signer   signer.Signer                       `json:"signer,omitempty"`
	Sealer   interface{ EnsureSlot(bool) error } `json:"sealer,omitempty"`
	Journal  storage.Backend                     `json:"journal"`
	Peers    networkcap.PeerView                 `json:"peers"`
	Router   ExchangeRouter                      `json:"router"`
}

// Host is a single-use resource and worker. The node starts the network
// first, runs the worker after the readiness barrier and calls Stop only
// after Run has returned. The database outlives individual reactors.
type Host struct {
	d      HostDeps
	rules  BatchRules
	db     storage.Database
	active *Reactor
}

func init() { pluginkit.Register("protocol/composed/batchbft/host", NewHost) }

func (d HostDeps) bind() (BatchRules, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Ledger) || capability.IsNil(d.Importer) || capability.IsNil(d.Journal) || capability.IsNil(d.Peers) || capability.IsNil(d.Router) {
		return nil, errors.New("missing BatchBFT reactor dependency")
	}
	if err := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Importer, d.Router, d.Peers); err != nil {
		return nil, err
	}
	if d.Ledger.LedgerID() == nil || d.Ledger.LedgerID() != d.Importer.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	return bindRules(d.Protocol)
}

func (d HostDeps) batchDeps(db storage.Database) BatchDeps {
	return BatchDeps{Protocol: d.Protocol, Ledger: d.Ledger, Importer: d.Importer, Signer: d.Signer, Observer: capability.IsNil(d.Signer), DB: db, Skew: time.Second}
}

func NewHost(_ struct{}, d HostDeps) (*Host, error) {
	if capability.IsNil(d.Sealer) != capability.IsNil(d.Signer) {
		return nil, errors.New("invalid BatchBFT host dependencies")
	}
	rules, err := d.bind()
	if err != nil {
		return nil, err
	}
	return &Host{d: d, rules: rules}, nil
}

func (h *Host) LedgerID() *core.LedgerIdentity { return h.d.Ledger.LedgerID() }

func (h *Host) Start(ctx context.Context) (err error) {
	if h.db != nil {
		return core.ErrClosed
	}
	fresh := h.d.Ledger.FreshLedger()
	if !capability.IsNil(h.d.Sealer) {
		if err = h.d.Sealer.EnsureSlot(fresh); err != nil {
			return err
		}
	}
	h.db, err = h.d.Journal.Open(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, h.Stop(ctx))
		}
	}()
	var anchor core.ID
	err = h.db.View(ctx, func(tx storage.Reader) error {
		if fresh {
			names, e := tx.Namespaces()
			if e != nil {
				return e
			}
			if len(names) != 0 {
				return errors.New("BatchBFT new ledger requires empty journal")
			}
			return nil
		}
		raw, e := tx.Get(cursorNS, []byte("anchor"))
		if e != nil {
			return fmt.Errorf("recover BatchBFT active anchor: %w", e)
		}
		if len(raw) == 0 {
			return core.ErrConflict
		}
		anchor = core.ID(raw)
		return nil
	})
	if err != nil {
		return err
	}
	return h.activate(ctx, anchor)
}

func (h *Host) activate(ctx context.Context, anchor core.ID) error {
	for {
		r := newReactor(h.d)
		r.started = time.Now()
		batch, err := openBoundBatch(ctx, h.d.batchDeps(h.db), anchor, hostLog, h.rules)
		if err != nil {
			return err
		}
		r.batch = batch
		batch.journal.progress = r.trace
		batch.journal.reportProgress()
		if err := r.Start(ctx); err != nil {
			return err
		}
		h.active = r
		p := r.batch.Checkpoint()
		log.Printf("BatchBFT shard=%d F=%d H=%d stage=ready recovery=%t observer=%t elapsed=%s", p.Shard, p.F, p.H, anchor != "", r.batch.deps.Observer, time.Since(r.started))
		if !r.complete {
			return nil
		}
		if err := h.retire(ctx); err != nil {
			return err
		}
		anchor = ""
	}
}

func (h *Host) PreReady() error {
	if h.active == nil {
		return core.ErrClosed
	}
	return h.active.PreReady()
}

func (h *Host) Run(ctx context.Context) error {
	for {
		if err := h.runBatch(ctx); err != nil {
			return err
		}
	}
}

func (h *Host) runBatch(ctx context.Context) error {
	if h.active == nil {
		return core.ErrClosed
	}
	if err := h.active.Run(ctx); err != nil {
		return err
	}
	if !h.active.complete {
		return errors.New("BatchBFT reactor exited before publication")
	}
	if err := h.retire(ctx); err != nil {
		return err
	}
	return h.activate(ctx, "")
}

func (h *Host) retire(ctx context.Context) error {
	r := h.active
	if err := r.Stop(ctx); err != nil {
		return err
	}
	h.active = nil
	p := r.batch.Checkpoint()
	log.Printf("BatchBFT shard=%d F=%d H=%d stage=installed elapsed=%s publish=%s", p.Shard, p.F, p.H, time.Since(r.started), time.Since(r.decided))
	return nil
}

func (h *Host) Stop(ctx context.Context) (err error) {
	if h.active != nil {
		err = h.active.Stop(ctx)
		h.active = nil
	}
	if h.db != nil {
		err = errors.Join(err, h.db.Close())
		h.db = nil
	}
	return err
}

func (r *Reactor) trace(st Status, proof Proof) {
	p := r.batch.Checkpoint()
	if st.Decision.Value != "" && r.decided.IsZero() {
		r.decided = time.Now()
		raw, _ := wirecodec.Marshal(proof)
		log.Printf("BatchBFT shard=%d F=%d H=%d stage=decision round=%d id=%x elapsed=%s votes=%d instance=%x proof=%x", p.Shard, p.F, p.H, st.Decision.Round, []byte(st.Decision.Value), time.Since(r.started), len(proof), r.batch.journal.committee.id, raw)
	} else if st.Floor != r.last && st.Decision.Value == "" {
		r.last = st.Floor
		log.Printf("BatchBFT shard=%d F=%d H=%d stage=vote round=%d phase=%d elapsed=%s since_guard=%s", p.Shard, p.F, p.H, r.last.Round, r.last.Phase, time.Since(r.started), time.Since(r.batch.start))
	}
}
