package batchbft

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/shard"
	dbcap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	repl "github.com/lengzhao/GoChainKit/replication"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

type faultBackend struct {
	dbcap.Backend
	db *faultDB
}

func (f *faultBackend) Open(ctx context.Context) (dbcap.Database, error) {
	db, err := f.Backend.Open(ctx)
	if err != nil {
		return nil, err
	}
	f.db = &faultDB{Database: db}
	return f.db, nil
}

type testGroup struct {
	*neighbor.Hub
	ledger chain.LinkedLedger
}

func (g *testGroup) Join(ctx context.Context, l chain.LinkedLedger) (func(), error) {
	g.ledger = l
	return g.Hub.Join(ctx, l)
}

type network struct {
	timing     ChoiceConfig
	management *system.Management
	governed   *poa.Governed
	config     storage.KVConfig
	group      *testGroup
	*fixture
	t         *testing.T
	ctx       context.Context
	chainDB   *faultBackend
	journalDB dbcap.Backend
	ledger    *storage.KVStore
	pool      core.Mempool
	importer  replication.BlockImporter
	deps      BatchDeps
	batch     *Batch
	schedule  poa.SlotSchedule
	protocols [Members]*composed.Protocol
	sealers   [Members]*poa.Sealer
	now       int64
	genesis   core.ID
	users     [2]suite.Key
}

func newNetwork(t *testing.T) *network {
	t.Helper()
	n := &network{t: t, ctx: t.Context(), fixture: setup(t), now: 2000}
	l := &shard.Layout{Platform: [32]byte{1}, Shard: 1, Delay: 60, PairMessages: 8, Chains: map[uint64]shard.Chain{1: {}}}
	n.configure(l, nil, nil)
	db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "chain.db")})
	must(t, err)
	n.chainDB = &faultBackend{Backend: db}
	n.deps = BatchDeps{Protocol: n.protocols[0], Signer: n.keys[20], Clock: n.clock, Skew: time.Second}
	n.start()
	n.genesis, err = n.ledger.Head(n.ctx)
	must(t, err)
	n.create()
	t.Cleanup(func() { must(t, n.ledger.Stop(context.Background())); must(t, n.deps.DB.Close()) })
	return n
}
func (n *network) configure(l *shard.Layout, refs shard.ReferenceSource, final References) {
	t := n.t
	m, err := poa.NewMembers(poa.MembersConfig{Members: n.set.Members})
	must(t, err)
	n.configureMembers(l, refs, final, m, nil, nil)
}

func (n *network) configureMembers(l *shard.Layout, refs shard.ReferenceSource, final References, m validator.Provider, election *system.ElectionConfig, alloc []assetcap.Allocation) {
	t := n.t
	verifier := suite.Verifier{}
	gt := int64(1000 + 2*l.Start(l.Shard))
	var startup uint64
	if l.Start(l.Shard) > 0 {
		startup = 2 * l.Delay
	}
	rules, err := poa.New(poa.Config{Startup: startup, GenesisTime: gt, SlotSeconds: 2, PlaceholderBlocks: true, Clock: n.clock}, poa.Deps{Members: m, Verifier: verifier})
	must(t, err)
	n.schedule = rules
	base, err := poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: m, Verifier: verifier})
	must(t, err)
	timing := n.timing
	if timing.TermSlots == 0 {
		timing.TermSlots = 240
	}
	choice, err := NewChoice(timing, ChoiceDeps{Base: base, Members: m, Verifier: verifier, References: final})
	must(t, err)
	net := account.ShardNetwork(l.Platform[:], l.Shard)
	for i := range n.users {
		k := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 80)}, 32))
		n.users[i] = suite.Key(k)
		alloc = append(alloc, assetcap.Allocation{Address: asset.AddressOf(k.Public().(ed25519.PublicKey)), Amount: assetcap.Units(100)})
	}
	for i, key := range n.keys {
		engine, err := account.New(account.Config{Network: net, Signatures: verifier, Allocations: alloc, Shard: &account.ShardConfig{Platform: l.Platform[:], ID: l.Shard, Management: n.management, Election: election}})
		must(t, err)
		n.protocols[i], err = composed.New(composed.Config{Network: net, GenesisTime: gt, Shard: l, References: refs, Clock: n.clock, Producer: []byte(n.set.Members[i].ID), StateCommitment: "state-tree/v1"}, engine, rules, choice)
		must(t, err)
		n.sealers[i], err = poa.NewSealer(poa.SealerConfig{Clock: n.clock}, poa.SealerDeps{Rule: rules, Signer: key})
		must(t, err)
	}
}
func (n *network) clock() time.Time { return time.Unix(n.now, 0) }
func (n *network) start() {
	t, p := n.t, n.protocols[0]
	var err error
	hub, err := neighbor.NewHub(struct{}{}, struct{}{})
	must(t, err)
	_, err = hub.Register(1, &neighbor.Local{})
	must(t, err)
	n.group = &testGroup{Hub: hub}
	n.ledger, err = storage.NewKV(n.config, storage.KVDeps{Backend: n.chainDB, Protocol: p, Group: n.group})
	must(t, err)
	must(t, n.ledger.Start(n.ctx))
	n.attach()
}
func (n *network) attach() {
	t, p := n.t, n.protocols[0]
	n.deps.Ledger = n.ledger
	exec, err := composed.NewExecutor(p, n.ledger)
	must(t, err)
	n.pool, err = mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 100, MaxBytes: 1 << 20}, mempool.Deps{Protocol: p, Ledger: n.ledger})
	must(t, err)
	n.importer, err = repl.NewImporter(repl.ImportConfig{}, repl.ImportDeps{Rules: p, Executor: exec, Ledger: n.ledger, Pool: n.pool})
	must(t, err)
	n.deps.Importer = n.importer.(Installer)
}
func (n *network) create() {
	var err error
	if n.deps.DB != nil {
		must(n.t, n.deps.DB.Close())
	}
	n.journalDB, err = backend.NewBolt(backend.BoltConfig{Path: filepath.Join(n.t.TempDir(), "votes.db")})
	must(n.t, err)
	n.deps.DB, err = n.journalDB.Open(n.ctx)
	must(n.t, err)
	n.batch, err = CreateBatch(n.ctx, n.deps)
	must(n.t, err)
	n.Committee = n.batch.journal.committee
}
func (n *network) restart() {
	var err error
	must(n.t, n.ledger.Stop(n.ctx))
	must(n.t, n.deps.DB.Close())
	n.start()
	n.deps.DB, err = n.journalDB.Open(n.ctx)
	must(n.t, err)
	n.batch, err = RecoverBatch(n.ctx, n.deps, n.point.Anchor)
	must(n.t, err)
}
func (n *network) tx(i int) core.Transaction {
	chainID := n.protocols[0].ExecutionModel().(*account.Engine).Chain()
	raw := account.Transaction{Shard: account.ShardID(1), Nonce: 1, MaxFee: assetcap.Units(2), Call: account.TransferCall(assetcap.Address{42}, assetcap.Units(uint64(i+1)))}
	must(n.t, raw.Sign(n.ctx, n.users[i], chainID))
	tx, err := account.Wrap(raw, chainID)
	must(n.t, err)
	return tx
}
func (n *network) unsigned(id core.ID, empty bool, txs ...core.Transaction) (core.Block, core.Block, int, uint64) {
	n.t.Helper()
	t, ctx := n.t, n.ctx
	parent, err := n.ledger.Block(ctx, id)
	must(t, err)
	h, err := n.ledger.LedgerHeight(ctx, id)
	must(t, err)
	i := poa.Proposer(h+1, 0, Members)
	p := n.protocols[i]
	var draft core.Block
	if empty {
		draft, err = p.Placeholder(ctx, parent)
	} else {
		draft, err = p.Draft(ctx, parent, txs)
	}
	must(t, err)
	snap, err := n.ledger.Snapshot(ctx, id)
	must(t, err)
	result, err := p.ExecuteWithHistory(ctx, n.ledger, snap, draft)
	must(t, snap.Close())
	must(t, err)
	b, err := p.Finalize(ctx, draft, result)
	must(t, err)
	return parent, b, i, h + 1
}
func (n *network) build(id core.ID, empty bool, txs ...core.Transaction) core.Block {
	n.t.Helper()
	t, ctx := n.t, n.ctx
	parent, b, i, height := n.unsigned(id, empty, txs...)
	if !empty {
		var err error
		now := n.now
		n.now = 1000 + int64(height)*2
		b, err = n.sealers[i].Seal(ctx, parent, b)
		n.now = now
		must(t, err)
	}
	return b
}
func (n *network) add(parent core.ID, empty bool, txs ...core.Transaction) core.ID {
	n.t.Helper()
	b := n.build(parent, empty, txs...)
	must(n.t, n.importer.Import(n.ctx, b, nil))
	return b.ID()
}
func (n *network) extend(parent core.ID, count int, empty bool) core.ID {
	n.t.Helper()
	for range count {
		parent = n.add(parent, empty)
	}
	return parent
}
func (n *network) check(head, f core.ID, pending bool) {
	n.t.Helper()
	got, err := n.ledger.Head(n.ctx)
	must(n.t, err)
	d, wait, err := n.ledger.Finality(n.ctx)
	must(n.t, err)
	block, checkpoint, err := n.ledger.CanonicalFinality(n.ctx, d.To.Height)
	must(n.t, err)
	if block != d.To || checkpoint != d.To {
		n.t.Fatalf("query got %v %v want %v", block, checkpoint, d.To)
	}
	if got != head || d.To.ID != f || wait != pending {
		n.t.Fatalf("head %x F %x pending %v, want %x %x %v", got, d.To.ID, wait, head, f, pending)
	}
	if f != n.genesis && len(d.Proof) == 0 {
		n.t.Fatal("missing certificate")
	}
}
func (n *network) decide(id core.ID) {
	must(n.t, n.batch.Accept(n.ctx, n.proof(n.t, Position{0, Precommit}, id)))
}

func TestBatchScoreAndLock(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	a := n.extend(n.genesis, 21, false)
	x := n.add(a, true)
	low := n.add(x, true)
	high := n.add(n.add(a, false), true)
	equal := n.add(x, false)
	must(t, n.batch.Refresh(ctx))
	n.restart()
	b := n.batch
	for id, score := range map[core.ID]uint64{low: 21, high: 22, equal: 22} {
		if b.journal.state.histories[id].score != score {
			t.Fatal("wrong history score")
		}
	}
	if b.Checkpoint().H != 23 {
		t.Fatal("first boundary")
	}
	n.now = 1048
	_, err := b.Sign(ctx, Position{0, Prevote})
	reject(t, err)
	n.now++
	must(t, b.Receive(ctx, n.vote(t, 0, Position{0, Proposal}, low)))
	v, err := b.Sign(ctx, Position{0, Prevote})
	must(t, err)
	if v.Value != "" {
		t.Fatal("accepted strictly lower score")
	}
	must(t, b.Accept(ctx, n.proof(t, Position{0, Prevote}, low)))
	v, err = b.Sign(ctx, Position{0, Precommit})
	must(t, err)
	if v.Value != low {
		t.Fatal("ignored current POL")
	}
	n.restart()
	b = n.batch
	must(t, b.Accept(ctx, n.proof(t, Position{1, Prevote}, low)))
	must(t, b.Receive(ctx, n.vote(t, 1, Position{1, Proposal}, high)))
	v, err = b.Sign(ctx, Position{1, Prevote})
	must(t, err)
	if v.Value != low {
		t.Fatal("lost lock after recovery")
	}
}

func TestBatchEqualAndPrior(t *testing.T) {
	n := newNetwork(t)
	ctx, b := n.ctx, n.batch
	a := n.extend(n.genesis, 21, false)
	x := n.add(a, true)
	low := n.add(x, true)
	high := n.add(n.add(a, false), true)
	must(t, b.Refresh(ctx))
	equal := n.add(x, false)
	must(t, b.Receive(ctx, n.vote(t, 0, Position{0, Proposal}, equal)))
	v, err := b.Sign(ctx, Position{0, Prevote})
	must(t, err)
	if v.Value != equal || status(t, b.journal).Best != high {
		t.Fatal("tie was ranked or replaced best")
	}
	must(t, b.Accept(ctx, n.proof(t, Position{0, Prevote}, low)))
	must(t, b.Accept(ctx, n.proof(t, Position{1, Prevote}, "")))
	must(t, b.Receive(ctx, n.vote(t, 1, Position{1, Proposal}, low)))
	v, err = b.Sign(ctx, Position{1, Prevote})
	must(t, err)
	if v.Value != low {
		t.Fatal("prior same-value POL ignored")
	}
}

func TestBatchMissingBodyAndSuffix(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	parent := n.extend(n.genesis, 22, true)
	b := n.build(parent, true)
	n.decide(b.ID())
	n.restart()
	if err := n.batch.Publish(ctx); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	n.check(parent, n.genesis, false)
	_, err := n.batch.Sign(ctx, Position{1, Prevote})
	reject(t, err)
	must(t, n.importer.Import(ctx, b, nil))
	suffix := n.extend(b.ID(), 24, false)
	must(t, n.batch.Refresh(ctx))
	must(t, n.batch.journal.Install(ctx, b.ID()))
	n.check(suffix, n.genesis, false)
	n.restart()
	must(t, n.batch.Publish(ctx))
	n.check(suffix, b.ID(), false)
	var backup bytes.Buffer
	must(t, n.ledger.ExportSnapshot(ctx, &backup))
	path := filepath.Join(t.TempDir(), "copy.db")
	must(t, n.ledger.RestoreSnapshot(ctx, &backup, path))
	copyDB, err := backend.NewBolt(backend.BoltConfig{Path: path})
	must(t, err)
	copyLedger, err := storage.NewKV(storage.KVConfig{}, storage.KVDeps{Protocol: n.protocols[0], Backend: copyDB})
	must(t, err)
	must(t, copyLedger.Start(ctx))
	cert, _, err := copyLedger.Finality(ctx)
	must(t, err)
	if cert.To.ID != b.ID() || cert.From.ID != n.genesis {
		t.Fatal("snapshot lost finality")
	}
	must(t, copyLedger.Stop(ctx))
	n.create()
	if n.point.F != 23 || n.point.H != 47 || n.point.Anchor != b.ID() {
		t.Fatal("second boundary")
	}
	must(t, n.batch.Refresh(ctx))
	if n.batch.journal.state.histories[suffix].score != 24 {
		t.Fatal("second batch signed count")
	}
	n.decide(suffix)
	must(t, n.batch.Publish(ctx))
	must(t, n.ledger.Prune(ctx, 1))
	n.restart()
	n.check(suffix, suffix, false)
	must(t, n.batch.Publish(ctx))
	old, err := n.ledger.AncestorAt(ctx, suffix, 1)
	must(t, err)
	if _, err = n.ledger.Snapshot(ctx, old); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("obsolete state not pruned", err)
	}
}

func TestBatchPublicationCrash(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "before"
		if committed {
			name = "after"
		}
		t.Run(name, func(t *testing.T) {
			n := newNetwork(t)
			ctx := n.ctx
			detached, attached := n.tx(0), n.tx(1)
			a := n.extend(n.genesis, 20, false)
			old := n.add(a, false, detached)
			old = n.add(old, false)
			old = n.extend(old, 4, true)
			target := n.add(n.extend(a, 2, true), false, attached)
			must(t, n.batch.Refresh(ctx))
			must(t, n.ledger.Prune(ctx, 1))
			n.decide(target)
			n.check(old, n.genesis, false)
			n.chainDB.db.at, n.chainDB.db.committed = 1, committed
			err := n.batch.Publish(ctx)
			if committed && !errors.Is(err, core.ErrCommitUnknown) || !committed && !errors.Is(err, interrupted) {
				t.Fatal(err)
			}
			n.restart()
			if committed {
				n.check(target, target, true)
				_, err := CreateBatch(ctx, n.deps)
				if !errors.Is(err, core.ErrConflict) {
					t.Fatal("could vote next checkpoint before reconciliation", err)
				}
				reject(t, n.importer.Import(ctx, n.build(target, true), nil))
			} else {
				n.check(old, n.genesis, false)
			}
			must(t, n.batch.Publish(ctx))
			must(t, n.batch.Publish(ctx))
			n.check(target, target, false)
			if _, err = n.ledger.Receipt(ctx, detached.ID()); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("stale receipt", err)
			}
			if _, err = n.ledger.Transaction(ctx, detached.ID()); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("stale confirmation", err)
			}
			tx, err := n.ledger.Transaction(ctx, attached.ID())
			must(t, err)
			receipt, err := n.ledger.Receipt(ctx, attached.ID())
			must(t, err)
			if tx.BlockID != target || receipt.TransactionID != attached.ID() {
				t.Fatal("wrong attached index")
			}
			list, err := n.pool.Candidates(ctx)
			must(t, err)
			if len(list) != 1 || list[0].ID() != detached.ID() {
				t.Fatal("detached tx not requeued", len(list))
			}
			snap, err := n.ledger.Snapshot(ctx, target)
			must(t, err)
			balance, err := account.Balance(ctx, snap, assetcap.Address{42})
			must(t, err)
			must(t, snap.Close())
			if balance != assetcap.Units(2) {
				t.Fatal("stale state")
			}
			for _, rewind := range []func(context.Context, chain.Rewind) error{n.group.ledger.CheckRewind, n.group.ledger.Rewind} {
				if err := rewind(ctx, chain.Rewind{Shard: 1, Old: target, Target: a}); !errors.Is(err, chain.ErrDependency) {
					t.Fatal("rewind crossed F", err)
				}
			}
			must(t, n.group.ledger.Reconsider(ctx, old, func(chain.BranchChange, func([]chain.Rewind) error) error { return errors.New("reconsider crossed F") }))
			n.add(old, false)
			n.check(target, target, false)
			must(t, n.ledger.VerifyAll(ctx))
			n.restart()
			n.check(target, target, false)
			d, _, err := n.ledger.Finality(ctx)
			must(t, err)
			d.Proof, err = wirecodec.Marshal(n.proof(t, Position{0, Prevote}, target))
			must(t, err)
			_, err = n.ledger.PublishDecision(ctx, d)
			reject(t, err)
		})
	}
}

func TestBatchProposalUsesOnlyCheckpointHistory(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	a := n.extend(n.genesis, 21, false)
	low := n.extend(a, 2, true)
	suffix := n.extend(low, 3, false)
	high := n.add(n.add(a, false), true)
	n.check(suffix, n.genesis, false)
	must(t, n.batch.Refresh(ctx))
	n.restart()
	st, err := n.batch.Status()
	must(t, err)
	if st.Best != high {
		t.Fatal("suffix affected checkpoint score")
	}
	body, ok := n.batch.History(high)
	if !ok {
		t.Fatal("missing best side history")
	}
	var blocks [][]byte
	must(t, wirecodec.Unmarshal(body, &blocks))
	incomplete, err := wirecodec.Marshal(blocks[:22])
	must(t, err)
	_, _, err = n.batch.history.VerifyHistory(ctx, n.point, incomplete)
	reject(t, err)
	blocks[21][len(blocks[21])-1] ^= 1
	damaged, err := wirecodec.Marshal(blocks)
	must(t, err)
	_, _, err = n.batch.history.VerifyHistory(ctx, n.point, damaged)
	reject(t, err)
	// Member 20 proposes round 20. Mixed participation can advance a round
	// without a non-nil POL, so only the best validated history is eligible.
	must(t, n.batch.Accept(ctx, n.proof(t, Position{20, Prevote}, "")))
	v, err := n.batch.Sign(ctx, Position{20, Proposal})
	must(t, err)
	if v.Value != high {
		t.Fatal("did not propose highest-scoring complete side branch")
	}
	must(t, n.batch.Accept(ctx, n.proof(t, Position{21, Prevote}, low)))
	must(t, n.batch.Accept(ctx, n.proof(t, Position{41, Prevote}, "")))
	v, err = n.batch.Sign(ctx, Position{41, Proposal})
	must(t, err)
	if v.Value != low {
		t.Fatal("did not re-propose valid POL")
	}
	n.decide(low)
	must(t, n.batch.Publish(ctx))
	n.check(suffix, low, false)
}

func TestBatchRejectsBrokenCursor(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	target := n.extend(n.genesis, 23, true)
	n.decide(target)
	must(t, n.batch.Publish(ctx))
	must(t, n.ledger.Stop(ctx))
	db, err := n.chainDB.Open(ctx)
	must(t, err)
	must(t, db.Update(ctx, func(w dbcap.Writer) error { return w.Delete("meta", []byte("finalityCursor")) }))
	must(t, db.Close())
	for range 2 {
		s, err := storage.NewKV(storage.KVConfig{}, storage.KVDeps{Protocol: n.protocols[0], Backend: n.chainDB})
		must(t, err)
		if err = s.Start(ctx); !errors.Is(err, core.ErrNotFound) {
			t.Fatal("recovered a ledger without its cursor", err)
		}
	}
}

// Reproduce a legacy journal with intact signatures and event digest but a
// prevote made under incorrect scoring. Real replay must not erase the vote.
type zeroScore struct{ historyReader }

func (h zeroScore) VerifyHistory(ctx context.Context, p Checkpoint, body []byte) (core.ID, uint64, error) {
	id, _, err := h.historyReader.VerifyHistory(ctx, p, body)
	return id, 0, err
}

func TestBatchRefusesIllegalLegacyVote(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	a := n.extend(n.genesis, 22, true)
	low := n.add(a, true)
	high := n.add(a, false)
	history := n.batch.history
	// A separate, isolated fixture DB and signing member, never the live log.
	db, err := backend.NewMemory().Open(ctx)
	must(t, err)
	defer db.Close()
	d := n.deps
	d.DB, d.Signer = db, n.keys[19]
	legacy, err := Create(ctx, n.Committee, Deps{DB: db, Signer: d.Signer, History: zeroScore{history}})
	must(t, err)
	for _, id := range []core.ID{high, low} {
		raw, err := history.collect(ctx, n.point, id)
		must(t, err)
		must(t, legacy.SaveHistory(ctx, id, raw))
	}
	must(t, legacy.Receive(ctx, n.vote(t, 0, Position{0, Proposal}, low)))
	vote, err := legacy.Sign(ctx, Position{0, Prevote}, low)
	must(t, err)
	legacy = nil
	for range 2 {
		_, err = RecoverBatch(ctx, d, n.genesis)
		if err == nil || !strings.Contains(err.Error(), "prevote violates") {
			t.Fatal("wrong legacy recovery result", err)
		}
	}
	// Reopen read-only with the historical scoring function to check evidence.
	audit, err := Recover(ctx, n.Committee, Deps{DB: db, Signer: d.Signer, History: zeroScore{history}})
	must(t, err)
	if signed := audit.Signed(); len(signed) != 1 || signed[0] != vote {
		t.Fatal("original signature lost")
	}
}

// Check the proposal against the histories known at its reservation. A
// later higher score cannot invalidate an already durable intent.
func TestBatchProposalReplay(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	parent := n.extend(n.genesis, 22, true)
	low, high := n.add(parent, true), n.add(parent, false)
	for _, tc := range []string{"illegal-signed", "illegal-intent", "later-high", "prior-pol", "ignored-pol"} {
		t.Run(tc, func(t *testing.T) {
			db, err := backend.NewMemory().Open(ctx)
			must(t, err)
			defer db.Close()
			fault := &faultDB{Database: db}
			d := n.deps
			d.DB = fault
			var round uint64
			if tc == "prior-pol" || tc == "ignored-pol" {
				round = 1
			}
			key := &countKey{Signer: n.keys[round]}
			d.Signer = key
			j, err := Create(ctx, n.Committee, Deps{fault, key, zeroScore{n.batch.history}})
			must(t, err)
			save := func(id core.ID) {
				raw, err := n.batch.history.collect(ctx, n.point, id)
				must(t, err)
				must(t, j.SaveHistory(ctx, id, raw))
			}
			save(low)
			if tc != "later-high" {
				save(high)
			}
			if round == 1 {
				must(t, j.Accept(ctx, n.proof(t, Position{0, Prevote}, low)))
				must(t, j.Accept(ctx, n.proof(t, Position{1, Prevote}, "")))
			}
			pos := Position{round, Proposal}
			chosen := low
			if tc == "ignored-pol" {
				chosen = high
			}
			if tc != "illegal-signed" {
				fault.at = 2
			}
			_, err = j.Sign(ctx, pos, chosen)
			if tc == "illegal-signed" {
				must(t, err)
			} else if !errors.Is(err, interrupted) {
				t.Fatal(err)
			}
			j = nil
			calls := key.calls
			b, err := RecoverBatch(ctx, d, n.genesis)
			if tc == "illegal-signed" || tc == "illegal-intent" || tc == "ignored-pol" {
				if err == nil || !strings.Contains(err.Error(), "proposal violates") || key.calls != calls {
					t.Fatal(err, key.calls)
				}
				return
			}
			must(t, err)
			// Refresh after recovery sees the higher scoring branch, but the
			// original intent still binds this signing position.
			must(t, b.Refresh(ctx))
			b = nil
			b, err = RecoverBatch(ctx, d, n.genesis)
			must(t, err)
			vote, err := b.Sign(ctx, pos)
			must(t, err)
			if vote.Value != low || status(t, b.journal).Best != high {
				t.Fatal("replaced original proposal")
			}
		})
	}
}

func TestBatchLedgerWithoutRecoveryAdmission(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	n.deps.Ledger = struct{ BatchLedger }{n.ledger}
	n.batch = nil
	var err error
	n.batch, err = RecoverBatch(ctx, n.deps, n.genesis)
	must(t, err)
	b := n.build(n.extend(n.genesis, 22, true), true)
	n.decide(b.ID())
	n.batch = nil
	n.batch, err = RecoverBatch(ctx, n.deps, n.genesis)
	must(t, err)
	reject(t, n.batch.PrepareRecovery(ctx, []core.Block{b}))
	must(t, n.importer.Import(ctx, b, nil))
	must(t, n.batch.Publish(ctx))
	n.check(b.ID(), b.ID(), false)
}

func TestBatchRecoveryAdmission(t *testing.T) {
	n, source := newNetwork(t), newNetwork(t)
	ctx := n.ctx
	prefix := n.extend(n.genesis, 21, true)
	main := n.add(prefix, false)
	main = n.add(main, true)
	main = n.add(main, false)
	branch, err := n.ledger.AncestorAt(ctx, main, 3)
	must(t, err)
	n.add(branch, false) // fill the only side slot
	n.config.SideBranches.MaxBlocks = 1
	n.restart()
	alt := source.extend(source.genesis, 21, true)
	if alt != prefix {
		t.Fatal("fixture chain mismatch")
	}
	x := source.build(alt, true)
	must(t, source.importer.Import(ctx, x, nil))
	y := source.build(x.ID(), false)
	suffix := []core.Block{x, y}
	blocked := func(b core.Block) {
		t.Helper()
		var e *chain.SideBranchError
		if err := n.importer.Import(ctx, b, nil); !errors.As(err, &e) || e.Reason != chain.SideLimit {
			t.Fatal("ordinary admission changed", err)
		}
	}
	blocked(x)
	reject(t, n.batch.PrepareRecovery(ctx, suffix))
	reject(t, n.ledger.PrepareDecision(ctx, chain.Decision{From: chain.Point{ID: n.genesis}, To: chain.Point{Height: 23, ID: y.ID()}}, suffix))
	blocked(x)
	for _, v := range n.proof(t, Position{0, Precommit}, y.ID()) {
		must(t, n.batch.Receive(ctx, v))
	}
	blocked(x) // a decision for y alone cannot identify an arbitrary sibling
	reject(t, n.batch.PrepareRecovery(ctx, []core.Block{y, x}))
	reject(t, n.batch.PrepareRecovery(ctx, []core.Block{x, x, y}))
	blocked(x)
	must(t, n.batch.PrepareRecovery(ctx, suffix))
	other, err := n.ledger.AncestorAt(ctx, main, 23)
	must(t, err)
	blocked(n.build(other, true))
	must(t, n.importer.Import(ctx, x, nil))
	n.restart()
	v, err := composed.Unwrap(y)
	must(t, err)
	v.Proof[0] ^= 1
	invalid, err := composed.Wrap(v)
	must(t, err)
	if invalid.ID() != y.ID() {
		t.Fatal("seal must not change ID")
	}
	reject(t, n.importer.Import(ctx, invalid, nil))
	if _, err = n.ledger.Block(ctx, y.ID()); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("stored invalid block", err)
	}
	must(t, n.importer.Import(ctx, y, nil))
	n.check(main, n.genesis, false)
	must(t, n.batch.Publish(ctx))
	n.restart()
	n.check(y.ID(), y.ID(), false)
	reject(t, n.batch.PrepareRecovery(ctx, suffix))
}

func TestBatchCertifiedBeyondDepth(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	prefix := n.extend(n.genesis, 22, true)
	missing := n.build(prefix, true)
	old := n.extend(prefix, storage.DefaultMaxForkDepth+1, false)
	var limit *chain.SideBranchError
	if err := n.importer.Import(ctx, missing, nil); !errors.As(err, &limit) || limit.Reason != chain.SideForkDepth {
		t.Fatal(err)
	}
	n.decide(missing.ID())
	n.restart()
	must(t, n.importer.Import(ctx, missing, nil))
	n.check(old, n.genesis, false)
	must(t, n.batch.Publish(ctx))
	n.restart()
	n.check(missing.ID(), missing.ID(), false)
}
