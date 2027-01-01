// KVStore persists protocol-neutral records using a transactional backend.
package storage

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	bodycap "github.com/lengzhao/GoChainKit/cap/body"
	"github.com/lengzhao/GoChainKit/cap/capability"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/observe"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

var buckets = []string{"meta", "blocks", "stateRoots", "nodes", "transactions", "receipts", "roots", "results"}

// Only the current ledger format is supported.
const storageFormat = "5"

type KVConfig struct {
	// AutoPruneInterval and AutoPruneRetain are local, opt-in history policy.
	AutoPruneInterval string `json:"autoPruneInterval,omitempty"`
	AutoPruneRetain   uint64 `json:"autoPruneRetain,omitempty"`
	// NodeCacheBytes bounds the state-tree node cache; 0 selects
	// DefaultNodeCacheBytes and a negative value disables caching.
	NodeCacheBytes int `json:"nodeCacheBytes,omitempty"`
	// SideBranches bounds stored non-canonical blocks of branch ledgers.
	SideBranches SideBranchConfig `json:"sideBranches,omitempty"`
	// FullBranchCheck makes Start of a branch ledger re-derive every stored
	// branch record and the whole confirmed-transaction index, as VerifyAll
	// does, instead of the bounded check (see recover.go). Start then costs
	// O(blocks) block decodes and policy callbacks.
	FullBranchCheck bool `json:"fullBranchCheck,omitempty"`
}
type KVDeps struct {
	Group        chaincap.BranchGroup       `json:"group,omitempty"`
	Archive      bodycap.TransactionArchive `json:"archive,omitempty"`
	Materializer bodycap.Materializer       `json:"materializer,omitempty"`
	Protocol     core.LedgerProtocol        `json:"protocol"`
	Policy       chaincap.BranchPolicy      `json:"policy,omitempty"`
	Backend      capstorage.Backend         `json:"backend"`
	// Observer optionally counts backend read and commit failures. Without it
	// the database handle is used unwrapped.
	Observer observe.StorageObserver `json:"observer,omitempty"`
}
type TransactionRecord = core.ConfirmedTransaction

// FreshLedger reports whether this Start initialized a new database.
// Consumers must check it after successful startup, before enabling signing.
func (s *KVStore) FreshLedger() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.fresh }

type KVStore struct {
	pruneInterval time.Duration
	pruneRetain   uint64
	pruneCancel   context.CancelFunc
	pruneDone     chan struct{}
	fresh         bool
	finality      decisionViewVerifier
	group         chaincap.BranchGroup
	linked        chaincap.LinkedProtocol
	leave         func()
	pruneMu       sync.RWMutex
	pinsMu        sync.Mutex
	pins          map[statetree.NodeID]int
	body          *bodyAccess
	mu            sync.RWMutex
	owner         *core.LedgerIdentity
	backend       capstorage.Backend
	p             core.LedgerProtocol
	policy        chaincap.BranchPolicy
	db            capstorage.Database
	stopped       bool
	starting      bool
	startDone     chan struct{}
	startCancel   context.CancelFunc
	beforeHead    func() error
	observer      observe.StorageObserver
	nodes         *nodeStore
	fullCheck     bool
	// genesis is the prepared genesis bound at Start, for VerifyAll.
	genesis    preparedCommit
	side       sideLimits
	evictSides bool
	// sideMu serializes branch imports and admission with the side index.
	sideMu   sync.Mutex
	recovery map[core.ID]uint64 // certified missing path, guarded by sideMu
	sides    sideIndex
	blocks   *blockCache
	// sidesDirty asks the next admission to rebuild the side index; set by
	// Prune without taking sideMu.
	sidesDirty atomic.Bool
}

func init() { pluginkit.Register("storage/kv", NewKV) }
func NewKV(c KVConfig, d KVDeps) (*KVStore, error) {
	if d.Backend == nil || d.Protocol == nil {
		return nil, fmt.Errorf("backend and protocol required")
	}
	if e := d.Protocol.Protocol().Validate(); e != nil {
		return nil, e
	}
	body, e := newBodyAccess(d.Protocol, d.Archive, d.Materializer)
	if e != nil {
		return nil, e
	}
	policy, e := resolvePolicy(d)
	if e != nil {
		return nil, e
	}
	if c.NodeCacheBytes == 0 {
		c.NodeCacheBytes = DefaultNodeCacheBytes
	}
	side, e := c.SideBranches.limits()
	if e != nil {
		return nil, e
	}
	protocolSafety, protocolOK := d.Protocol.(chaincap.SideBranchPruning)
	policySafety, policyOK := policy.(chaincap.SideBranchPruning)
	evict := protocolOK && policyOK && protocolSafety.AllowsSideBranchPruning() && policySafety.AllowsSideBranchPruning()
	s := &KVStore{pins: make(map[statetree.NodeID]int), policy: policy, body: body, owner: core.NewLedgerIdentity(), backend: d.Backend, p: d.Protocol, observer: d.Observer, side: side, evictSides: evict, fullCheck: c.FullBranchCheck}
	if c.AutoPruneInterval != "" || c.AutoPruneRetain != 0 {
		interval, err := time.ParseDuration(c.AutoPruneInterval)
		if err != nil || interval <= 0 || c.AutoPruneRetain == 0 || policy == nil {
			return nil, fmt.Errorf("automatic pruning requires branch finality, positive interval and retain window")
		}
		s.pruneInterval, s.pruneRetain = interval, c.AutoPruneRetain
	}
	if source, ok := d.Protocol.(interface {
		DecisionVerifier() chaincap.DecisionVerifier
	}); ok {
		if v := source.DecisionVerifier(); v != nil {
			verifier, ok := v.(decisionViewVerifier)
			if !ok || capability.IsNil(verifier) {
				return nil, fmt.Errorf("external finality requires VerifyDecisionAt with the ledger view")
			}
			s.finality = verifier
			if policy == nil {
				return nil, fmt.Errorf("external finality requires branch policy")
			}
			// Admission cannot evict an undecided history based on head depth.
			s.evictSides = false
		}
	}
	if d.Group != nil {
		linked, ok := d.Protocol.(chaincap.LinkedProtocol)
		if !ok || linked.BranchShard() == 0 || policy == nil {
			return nil, fmt.Errorf("linked ledger requires shard references and branch policy")
		}
		s.group, s.linked = d.Group, linked
	}
	if body == nil {
		s.blocks = newBlockCache()
	}
	s.nodes = newNodeStore(c.NodeCacheBytes, s.database)
	return s, nil
}
func (s *KVStore) Protocol() core.ProtocolDescriptor { return s.p.Protocol() }
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	e := gob.NewEncoder(&b).Encode(v)
	return b.Bytes(), e
}
func put(tx capstorage.Writer, b string, k []byte, v any) error {
	data, e := encode(v)
	if e != nil {
		return e
	}
	return tx.Put(b, k, data)
}
func get(tx capstorage.Reader, b string, k []byte, v any) error {
	data, e := tx.Get(b, k)
	if e == capstorage.ErrNotFound {
		return core.ErrNotFound
	}
	if e != nil {
		return e
	}
	return decodeGob(data, v)
}
func decodeGob(data []byte, v any) error { return gob.NewDecoder(bytes.NewReader(data)).Decode(v) }
func (s *KVStore) Start(ctx context.Context) error {
	if s.group != nil {
		ctx = s.group.RecoveryContext(ctx)
	}
	if err := s.openLedger(ctx); err != nil {
		return err
	}
	if s.group == nil {
		s.startPruning()
		return nil
	}
	var peer chaincap.LinkedLedger = linkedLedger{s, s.linked}
	if s.finality == nil {
		// KVStore also implements Finality when it is disabled. Only lend
		// the group the base contract in that case.
		peer = struct{ chaincap.LinkedLedger }{peer}
	}
	leave, err := s.group.Join(ctx, peer)
	if err != nil {
		return errors.Join(err, s.Stop(context.Background()))
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		leave()
		return core.ErrClosed
	}
	s.leave = leave
	s.mu.Unlock()
	s.startPruning()
	return nil
}
func (s *KVStore) openLedger(ctx context.Context) (err error) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return core.ErrClosed
	}
	if s.db != nil || s.starting {
		s.mu.Unlock()
		return fmt.Errorf("already started or starting")
	}
	ctx, cancel := context.WithCancel(ctx)
	s.starting = true
	s.startDone = make(chan struct{})
	s.startCancel = cancel
	done := s.startDone
	s.mu.Unlock()
	var database capstorage.Database
	defer func() {
		s.mu.Lock()
		if err == nil && (s.stopped || ctx.Err() != nil) {
			err = core.ErrClosed
		}
		if err == nil {
			s.db = database
		} else if database != nil {
			database.Close()
		}
		s.starting = false
		s.startCancel = nil
		close(done)
		s.mu.Unlock()
		cancel()
	}()
	g, e := prepareGenesis(ctx, s.p, s.body)
	if e != nil {
		return e
	}
	desc := s.p.Protocol()
	var genesisBranch branchNode
	wp, _ := s.p.(chaincap.BranchProtocol)
	isWork := s.policy != nil
	if isWork {
		genesisBranch, e = branchGenesis(ctx, wp, s.policy, g, s.body)
		if e != nil {
			return e
		}
	}
	database, e = s.backend.Open(ctx)
	if e != nil {
		return e
	}
	if s.observer != nil {
		database = observedDatabase{database, s.observer}
	}
	fresh := false
	e = database.Update(ctx, func(tx capstorage.Writer) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		if exists, e := tx.HasNamespace("meta"); e != nil {
			return e
		} else if exists {
			if has, err := tx.HasNamespace(decisionNS); err != nil {
				return err
			} else if has != (s.finality != nil) {
				return fmt.Errorf("database finality capability mismatch")
			}
			if s.group == nil {
				if _, err := tx.Get("meta", rewindKey); err == nil {
					return fmt.Errorf("pending rewinds require linked ledger recovery")
				} else if err != capstorage.ErrNotFound {
					return err
				}
			}
			format, e := tx.Get("meta", []byte("format"))
			if e != nil {
				return e
			}
			if !bytes.Equal(format, []byte(storageFormat)) {
				return fmt.Errorf("unsupported storage format")
			}
			var stored core.ProtocolDescriptor
			if e := get(tx, "meta", []byte("protocol"), &stored); e != nil {
				return e
			}
			policyBytes, e := tx.Get("meta", []byte("branchPolicy"))
			if e != nil && e != capstorage.ErrNotFound {
				return e
			}
			storedPolicy := string(policyBytes)
			expectedPolicy := ""
			if s.policy != nil {
				expectedPolicy = s.policy.PolicyID()
			}
			if storedPolicy != expectedPolicy {
				return fmt.Errorf("database branch policy mismatch")
			}
			if stored != desc {
				return fmt.Errorf("database protocol mismatch")
			}
			var genesisID core.ID
			var genesisRoot core.Commitment
			var genesisBytes []byte
			if e := get(tx, "meta", []byte("genesisID"), &genesisID); e != nil {
				return e
			}
			if e := get(tx, "meta", []byte("genesisRoot"), &genesisRoot); e != nil {
				return e
			}
			if e := get(tx, "meta", []byte("genesisBytes"), &genesisBytes); e != nil {
				return e
			}
			if genesisID != g.ID || genesisRoot != g.Root || !bytes.Equal(genesisBytes, g.Block) {
				return fmt.Errorf("database genesis mismatch")
			}
			if has, e := tx.HasNamespace(linksNS); e != nil {
				return e
			} else if isWork != has {
				return fmt.Errorf("database branch capability mismatch")
			}
			if has, e := tx.HasNamespace("branches"); e != nil {
				return e
			} else if has {
				return fmt.Errorf("unexpected format-4 branch records")
			}
			if isWork {
				if has, e := tx.HasNamespace(canonicalNS); e != nil {
					return e
				} else if !has {
					return fmt.Errorf("missing branch index")
				}
			}
			for _, b := range buckets {
				if has, e := tx.HasNamespace(b); e != nil {
					return e
				} else if !has {
					return fmt.Errorf("missing bucket")
				}
			}
			return nil
		}
		if names, e := tx.Namespaces(); e != nil {
			return e
		} else if len(names) != 0 {
			return fmt.Errorf("unrecognized database")
		}
		fresh = true
		for _, b := range buckets {
			if e := tx.CreateNamespace(b); e != nil {
				return e
			}
		}
		if isWork {
			if s.finality != nil {
				if err := tx.CreateNamespace(decisionNS); err != nil {
					return err
				}
				if err := put(tx, "meta", cursorKey, chaincap.Point{ID: g.ID}); err != nil {
					return err
				}
			}
			if e := tx.Put("meta", []byte("branchPolicy"), []byte(s.policy.PolicyID())); e != nil {
				return e
			}
			for _, ns := range []string{linksNS, canonicalNS} {
				if e := tx.CreateNamespace(ns); e != nil {
					return e
				}
			}
			if e := tx.Put(linksNS, []byte(g.ID), encodeLink(linkOf(genesisBranch, 0))); e != nil {
				return e
			}
			if e := tx.Put(canonicalNS, heightKey(0), []byte(g.ID)); e != nil {
				return e
			}
		}
		if e := tx.Put("meta", []byte("format"), []byte(storageFormat)); e != nil {
			return e
		}
		if e := putNodes(tx, g.nodes); e != nil {
			return e
		}
		for _, v := range []struct {
			b string
			k []byte
			v any
		}{{"meta", []byte("genesisID"), g.ID}, {"meta", []byte("genesisRoot"), g.Root}, {"meta", []byte("genesisBytes"), g.Block}, {"meta", []byte("protocol"), desc}, {"meta", []byte("head"), g.ID}, {"blocks", []byte(g.ID), g.Block}, {"stateRoots", []byte(g.ID), g.Tree}, {"roots", []byte(g.ID), g.Root}} {
			if e := put(tx, v.b, v.k, v.v); e != nil {
				return e
			}
		}
		return nil
	})

	if e != nil {
		return e
	}
	s.mu.Lock()
	s.fresh = fresh
	s.mu.Unlock()
	s.genesis = g
	return s.verifyOpened(ctx, database, g, wp)
}
func (s *KVStore) Stop(ctx context.Context) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	s.mu.Lock()
	s.stopped = true
	if s.pruneCancel != nil {
		s.pruneCancel()
		done := s.pruneDone
		s.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		s.mu.Lock()
	}
	if s.leave != nil {
		leave := s.leave
		s.leave = nil
		s.mu.Unlock()
		leave()
		s.mu.Lock()
	}
	if s.starting {
		cancel, done := s.startCancel, s.startDone
		cancel()
		s.mu.Unlock()
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	e := s.db.Close()
	s.db = nil
	return e
}
func (s *KVStore) view(ctx context.Context, fn func(capstorage.Reader) error) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return core.ErrClosed
	}
	return s.db.View(ctx, fn)
}
func (s *KVStore) canonicalView(ctx context.Context, fn func(capstorage.Reader) error) error {
	if s.group != nil {
		done, err := s.group.BeginRead(ctx)
		if err != nil {
			return err
		}
		defer done()
	}
	return s.view(ctx, fn)
}
func (s *KVStore) Head(ctx context.Context) (core.ID, error) {
	var h core.ID
	e := s.canonicalView(ctx, func(tx capstorage.Reader) error { return get(tx, "meta", []byte("head"), &h) })
	return h, e
}
func (s *KVStore) Block(ctx context.Context, id core.ID) (core.Block, error) {
	var data []byte
	e := s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "blocks", []byte(id), &data) })
	if e != nil {
		return nil, e
	}
	if b := s.blocks.get(id, len(data)); b != nil {
		return b, nil
	}
	b, e := decodeLocalBlock(ctx, s.p, data, id, s.body)
	if e == nil {
		s.blocks.put(id, len(data), b)
	}
	return b, e
}
func (s *KVStore) Receipt(ctx context.Context, id core.ID) (core.Receipt, error) {
	var r core.Receipt
	e := s.canonicalView(ctx, func(tx capstorage.Reader) error { return get(tx, "receipts", []byte(id), &r) })
	return r, e
}
func (s *KVStore) Transaction(ctx context.Context, id core.ID) (TransactionRecord, error) {
	var r storedTransaction
	e := s.canonicalView(ctx, func(tx capstorage.Reader) error { return get(tx, "transactions", []byte(id), &r) })
	if e != nil {
		return TransactionRecord{}, e
	}
	t, e := decodeStoredTransaction(s.p, r.Data, id, true)
	return TransactionRecord{Transaction: t, BlockID: r.BlockID, Index: r.Index}, e
}

// Snapshot opens one immutable state version in O(1). Reads load tree nodes
// on demand and verify each node's hash, so local corruption surfaces on the
// path that touches it rather than through a full recomputation per snapshot.
func (s *KVStore) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	s.pinsMu.Lock()
	defer s.pinsMu.Unlock()
	var tree statetree.NodeID
	var root core.Commitment
	e := s.view(ctx, func(tx capstorage.Reader) error {
		if e := get(tx, "stateRoots", []byte(id), &tree); e != nil {
			return e
		}
		return get(tx, "roots", []byte(id), &root)
	})
	if e != nil {
		return nil, e
	}
	if s.pins == nil {
		s.pins = make(map[statetree.NodeID]int)
	}
	s.pins[tree]++
	return &pinnedReader{Reader: statetree.NewReader(s.nodes, tree, root), owner: s, tree: tree}, nil
}

// database returns the open handle for node reads.
func (s *KVStore) database() (capstorage.Database, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, core.ErrClosed
	}
	return s.db, nil
}
func (s *KVStore) Commit(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult) error {
	if s.policy == nil {
		s.pruneMu.RLock()
		defer s.pruneMu.RUnlock()
	}
	if s.policy != nil {
		_, e := s.importBlock(ctx, parent, b, r, true)
		return e
	}
	if b == nil {
		return fmt.Errorf("nil block")
	}
	var exists bool
	head, e := s.Head(ctx)
	if e != nil {
		return e
	}
	e = s.view(ctx, func(tx capstorage.Reader) error {
		var e error
		exists, e = hasRecord(tx, "blocks", []byte(b.ID()))
		return e
	})
	if e != nil {
		return e
	}
	if exists {
		return core.ErrAlreadyCommitted
	}
	if parent != head {
		return core.ErrConflict
	}
	v, e := prepareCommit(ctx, s.p, s, s.nodes, parent, b, r, s.body)
	if e != nil {
		return e
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return core.ErrClosed
	}
	e = s.db.Update(ctx, func(tx capstorage.Writer) error { return s.commit(ctx, tx, parent, v) })
	if errors.Is(e, capstorage.ErrCommitUnknown) {
		return errors.Join(core.ErrCommitUnknown, e)
	}
	if e == nil {
		s.cacheNodes(v.nodes)
	}
	return e
}
func (s *KVStore) commit(ctx context.Context, tx capstorage.Writer, parent core.ID, v preparedCommit) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if exists, e := hasRecord(tx, "blocks", []byte(v.ID)); e != nil {
		return e
	} else if exists {
		return core.ErrAlreadyCommitted
	}
	var head core.ID
	if e := get(tx, "meta", []byte("head"), &head); e != nil {
		return e
	}
	if head != parent {
		return core.ErrConflict
	}
	for id := range v.Transactions {
		if exists, e := hasRecord(tx, "transactions", []byte(id)); e != nil {
			return e
		} else if exists {
			return fmt.Errorf("transaction already confirmed")
		}
	}
	if e := putNodes(tx, v.nodes); e != nil {
		return e
	}
	for _, item := range []struct {
		b string
		v any
	}{{"blocks", v.Block}, {"stateRoots", v.Tree}, {"roots", v.Root}, {"results", v.Result}} {
		if e := put(tx, item.b, []byte(v.ID), item.v); e != nil {
			return e
		}
	}
	for id, r := range v.Transactions {
		if e := put(tx, "transactions", []byte(id), r); e != nil {
			return e
		}
	}
	for id, r := range v.Receipts {
		if e := put(tx, "receipts", []byte(id), r); e != nil {
			return e
		}
	}
	if s.beforeHead != nil {
		if e := s.beforeHead(); e != nil {
			return e
		}
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	return put(tx, "meta", []byte("head"), v.ID)
}

func (s *KVStore) LedgerID() *core.LedgerIdentity { return s.owner }

var _ core.Ledger = (*KVStore)(nil)

func hasRecord(tx capstorage.Reader, n string, k []byte) (bool, error) {
	_, e := tx.Get(n, k)
	if e == capstorage.ErrNotFound {
		return false, nil
	}
	return e == nil, e
}

// cacheNodes warms the node cache with nodes from a durable commit.
func (s *KVStore) cacheNodes(nodes map[statetree.NodeID][]byte) {
	for id, enc := range nodes {
		s.nodes.add(id, enc)
	}
}

// ReceiptBlock reads one immutable branch result by block ID. Transaction
// lookups alone cannot reconstruct a fork, since they follow the current head.
func (s *KVStore) ReceiptBlock(ctx context.Context, id core.ID) (core.ID, []core.Receipt, error) {
	var r struct {
		BlockID, Parent core.ID
		Receipts        []core.Receipt
	}
	err := s.view(ctx, func(tx capstorage.Reader) error {
		if id == s.genesis.ID {
			return nil
		}
		if err := get(tx, "results", []byte(id), &r); err != nil {
			return err
		}
		if r.BlockID != id || r.Parent == "" {
			return fmt.Errorf("invalid result for block %x", id)
		}
		return nil
	})
	return r.Parent, r.Receipts, err
}
