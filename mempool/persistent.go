package mempool

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/cap/replication"
	db "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/mempool/policy"
	"github.com/lengzhao/pluginkit"
)

type PersistentDeps struct {
	Protocol core.TransactionProtocol `json:"protocol"`
	Ledger   core.LedgerReader        `json:"ledger"`
	Backend  db.Backend               `json:"backend"`
	Policy   policy.Policy            `json:"policy,omitempty"`
	Observer observe.MempoolObserver  `json:"observer,omitempty"`
}

type Persistent interface {
	core.Mempool
	core.Lifecycle
}

type persistent struct {
	*pool
	backend db.Backend
	deps    Deps
}

func init() { pluginkit.Register("mempool/persistent", NewPersistent) }

func NewPersistent(c MemoryConfig, d PersistentDeps) (Persistent, error) {
	if capability.IsNil(d.Backend) || capability.IsNil(d.Ledger) {
		return nil, errors.New("persistent pool requires backend and ledger")
	}
	deps := Deps{Protocol: d.Protocol, Ledger: d.Ledger, Policy: d.Policy, Observer: d.Observer}
	p, err := newPool(c, deps)
	if err != nil {
		return nil, err
	}
	if p.checker == nil {
		return nil, errors.New("persistent pool requires stateful admission")
	}
	p.journal = &journal{fault: db.ErrClosed}
	return &persistent{pool: p, backend: d.Backend, deps: deps}, nil
}

func (p *persistent) LedgerID() *core.LedgerIdentity { return p.ledger.LedgerID() }

const poolNS = "mempool/v1"

type record struct {
	Data       []byte
	Order      uint64
	DeferredAt int64
}

type saved struct {
	id core.ID
	r  record
}

type journal struct {
	store   db.Database
	fault   error
	pending map[core.ID]*record
}

func (j *journal) status() error {
	if j == nil {
		return nil
	}
	return j.fault
}
func (j *journal) record(e entry) {
	r := &record{Data: e.data, Order: e.order}
	if e.deferred {
		r.DeferredAt = e.since.UnixNano()
	}
	j.pending[e.id] = r
}
func (j *journal) drop(id core.ID) { j.pending[id] = nil }

// Changes to pool membership and deferred age share the admission's commit.
// Once mutation begins, a disconnected caller cannot cancel the local commit.
// An uncertain write fences this instance until recovery from the actual DB.
func (p *pool) flush(ctx context.Context) error {
	j := p.journal
	if j == nil || len(j.pending) == 0 {
		return nil
	}
	if j.fault != nil {
		return j.fault
	}
	err := j.store.Update(context.WithoutCancel(ctx), func(w db.Writer) error {
		for id, r := range j.pending {
			k := []byte("tx/" + string(id))
			if r == nil {
				if err := w.Delete(poolNS, k); err != nil {
					return err
				}
				continue
			}
			raw, err := wirecodec.Marshal(*r)
			if err != nil {
				return err
			}
			if err = w.Put(poolNS, k, raw); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		j.fault = fmt.Errorf("mempool persistence failed, restart required: %w", err)
		return j.fault
	}
	clear(j.pending)
	return nil
}

func (p *persistent) Start(ctx context.Context) error {
	p.maintain.Lock()
	defer p.maintain.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.journal.store != nil {
		return errors.New("pool already started")
	}
	store, err := p.backend.Open(ctx)
	if err != nil {
		return err
	}
	fresh, err := newPool(p.cfg, p.deps)
	if err == nil {
		fresh.now = p.now
		err = fresh.restore(ctx, store)
	}
	if err != nil {
		return errors.Join(err, store.Close())
	}
	p.entries, p.ids, p.senders = fresh.entries, fresh.ids, fresh.senders
	p.bytes, p.deferred, p.seq = fresh.bytes, fresh.deferred, fresh.seq
	p.slots = fresh.slots
	p.journal = fresh.journal
	return nil
}

func (p *persistent) Stop(context.Context) error {
	p.maintain.Lock()
	defer p.maintain.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	store := p.journal.store
	p.journal = &journal{fault: db.ErrClosed}
	if store == nil {
		return nil
	}
	return store.Close()
}

func (p *pool) restore(ctx context.Context, store db.Database) error {
	binding, err := json.Marshal(p.Protocol())
	if err != nil {
		return err
	}
	var rows []saved
	err = store.Update(ctx, func(w db.Writer) error {
		exists, e := w.HasNamespace(poolNS)
		if e != nil {
			return e
		}
		if !exists {
			names, e := w.Namespaces()
			if e != nil {
				return e
			}
			if len(names) > 0 {
				return errors.New("mempool requires a dedicated database")
			}
			if e = w.CreateNamespace(poolNS); e != nil {
				return e
			}
			return w.Put(poolNS, []byte("protocol"), binding)
		}
		got, e := w.Get(poolNS, []byte("protocol"))
		if e != nil {
			return e
		}
		if !bytes.Equal(got, binding) {
			return errors.New("mempool protocol mismatch")
		}
		return w.Scan(poolNS, []byte("tx/"), func(k, v []byte) error {
			var r record
			if e := wirecodec.Unmarshal(v, &r); e != nil {
				return e
			}
			if len(k) <= 3 || r.Order == 0 {
				return errors.New("invalid mempool record")
			}
			rows = append(rows, saved{core.ID(k[3:]), r})
			return nil
		})
	})
	if err != nil {
		return err
	}
	slices.SortFunc(rows, func(a, b saved) int { return cmp.Compare(a.r.Order, b.r.Order) })
	j := &journal{store: store, pending: make(map[core.ID]*record)}
	if len(rows) > 0 {
		if err = p.replay(ctx, rows, j); err != nil {
			return err
		}
	}
	p.journal = j
	return p.flush(ctx)
}

// Replay against one head before exposing any entry. A transaction already
// included before the node crashed must not be relayed again.
func (p *pool) replay(ctx context.Context, rows []saved, j *journal) (err error) {
	h, err := p.openHead(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, h.state.Close()) }()
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i > 0 && rows[i-1].r.Order == row.r.Order {
			return errors.New("duplicate mempool sequence")
		}
		tx, e := p.protocol.DecodeTransaction(row.r.Data)
		if e != nil {
			return e
		}
		if tx == nil || tx.ID() != row.id {
			return errors.New("mempool transaction identity mismatch")
		}
		raw, e := p.protocol.EncodeTransaction(tx)
		if e != nil {
			return e
		}
		if !bytes.Equal(raw, row.r.Data) {
			return errors.New("noncanonical mempool transaction")
		}
		j.drop(row.id)
		receipt, e := p.ledger.Receipt(ctx, row.id)
		if e == nil {
			if receipt.TransactionID != row.id {
				return errors.New("mismatched ledger receipt")
			}
			continue
		}
		if !replication.OnlyMissing(e) {
			return e
		}
		if e = p.protocol.ValidateTransaction(ctx, tx); e != nil {
			return e
		}
		a, e := p.classify(ctx, h, tx)
		if invalidAtHead(e) {
			continue
		}
		if e != nil {
			return e
		}
		item := entry{tx: tx, id: row.id, data: row.r.Data, head: h.id, sender: a.Sender, reason: a.Reason, blocked: a.Blocked, deferred: a.Deferred, gap: a.Gap}
		if row.r.DeferredAt != 0 {
			item.since = time.Unix(0, row.r.DeferredAt)
			age := p.now().Sub(item.since)
			if age >= p.ttl || a.Deferred && p.policy != nil && p.policy.Expired(item.metadata(), age) {
				continue
			}
		}
		if e = p.insert(item); e != nil {
			if errors.Is(e, core.ErrReplacement) {
				continue
			} // legacy database with competing transactions
			return fmt.Errorf("restore mempool: %w", e)
		}
	}
	for _, item := range p.entries {
		j.record(item)
	}
	return nil
}
