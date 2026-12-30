package bench

// Shared harness for the scaling baselines (chain height, branches, disk
// growth, restart). Every node is the production plugin stack on a real bolt
// file: storage/kv + storage/backend/bolt, mempool/memory, builder/selector/fifo,
// builder/basic, protocol/kv/executor (wrapped by protocol/powkv/executor in branch mode) and
// replication/importer. Branch mode is the pow preset (powkv + cumulative-work/v1);
// linear mode is the single preset (kv, no branch records).
//
// Scale is parameterised through environment variables so the same code runs
// as a local baseline and as a seconds-long CI smoke (see docs/performance.md):
//
//	GCK_BENCH_HEIGHTS   chain heights            (default 1000,10000)
//	GCK_BENCH_SIDES     side-chain counts        (default 0,10,100)
//	GCK_BENCH_STATES    state sizes for restart  (default 1000,10000,100000)
//	GCK_BENCH_WRITES    new keys per block       (default 1,10,100,1000)
//	GCK_BENCH_BLOCKS    blocks per disk sample   (default 50)
//	GCK_BENCH_BASE      main height under sides  (default 1000)
//
// Fixtures are built once per process and copied per benchmark, so growing a
// 10k-block chain is paid once rather than per sub-benchmark.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/protocol/powkv"
	replication "github.com/lengzhao/GoChainKit/replication"
	storage "github.com/lengzhao/GoChainKit/storage"
	backend "github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

const (
	modeLinear = "linear" // single preset: kv protocol, no branch records
	modeBranch = "branch" // pow preset: powkv + cumulative-work/v1 branch ledger

	benchChainID = "bench"
	// heightTxs and heightKeys shape height fixtures: a few transactions per
	// block over a fixed key space, so state stays ~heightKeys entries and the
	// height is the only variable.
	heightTxs  = 10
	heightKeys = 1000
)

func envInts(b *testing.B, name string, def []int) []int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	var out []int
	for _, f := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 0 {
			b.Fatalf("%s: invalid value %q", name, f)
		}
		out = append(out, n)
	}
	return out
}

func envInt(b *testing.B, name string, def int) int {
	return envInts(b, name, []int{def})[0]
}

// account signs kv transactions with a deterministic key and its own nonce.
type account struct {
	key   ed25519.PrivateKey
	nonce uint64
}

func newAccount(seed string) *account {
	s := sha256.Sum256([]byte(seed))
	return &account{key: ed25519.NewKeyFromSeed(s[:])}
}

// tx signs the next transaction writing key. The value is size pseudo-random
// bytes unique per (signer, nonce): constant values would let content-addressed
// state-tree leaves deduplicate and understate node storage.
func (a *account) tx(b *testing.B, key string, size int) core.Transaction {
	a.nonce++
	value := make([]byte, 0, size+sha256.Size)
	seed := sha256.Sum256(append(append([]byte(key), a.key[32:]...), strconv.FormatUint(a.nonce, 10)...))
	for len(value) < size {
		value = append(value, seed[:]...)
		seed = sha256.Sum256(seed[:])
	}
	t := kv.Transaction{ChainID: benchChainID, Nonce: a.nonce, Key: []byte(key), Value: value[:size]}
	if err := t.Sign(b.Context(), signertest.Local(a.key)); err != nil {
		b.Fatal(err)
	}
	w, err := kv.WrapTransaction(t)
	if err != nil {
		b.Fatal(err)
	}
	return w
}

// node is one ledger plus its producer/importer stack on a bolt file.
type node struct {
	mode  string
	ctx   context.Context
	path  string
	proto core.Protocol
	store *storage.KVStore
	pool  core.Mempool
	build core.BlockBuilder
	exec  core.Executor
	imp   replicationcap.BlockImporter // branch mode only
	// main issues main-chain transactions; keyN counts keys written.
	main *account
	keyN uint64
}

type branchProto interface {
	core.Protocol
	Parent(core.Block) (core.ID, error)
	BlockHeight(core.Block) (uint64, error)
	Draft(context.Context, core.Block, []core.Transaction) (core.Block, error)
	Finalize(context.Context, core.Block, core.ExecutionResult) (core.Block, error)
}

// protocols returns the ledger protocol and executor for a mode.
func protocols(b *testing.B, mode string) (core.Protocol, core.Executor) {
	base, err := kv.New(kv.Config{ChainID: benchChainID, StateCommitment: "state-tree/v1"})
	if err != nil {
		b.Fatal(err)
	}
	inner, err := kv.NewExecutor(base)
	if err != nil {
		b.Fatal(err)
	}
	if mode == modeLinear {
		return base, inner
	}
	p, err := powkv.New(powkv.Config{ChainID: benchChainID, StateCommitment: "state-tree/v1"})
	if err != nil {
		b.Fatal(err)
	}
	ex, err := powkv.NewExecutor(p, inner)
	if err != nil {
		b.Fatal(err)
	}
	return p, ex
}

// startLedger constructs and starts storage/kv on path (the restart path).
func startLedger(b *testing.B, p core.LedgerProtocol, path string) *storage.KVStore {
	be, err := backend.NewBolt(backend.BoltConfig{Path: path})
	if err != nil {
		b.Fatal(err)
	}
	s, err := storage.NewKV(storage.KVConfig{}, storage.KVDeps{Backend: be, Protocol: p})
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	return s
}

func openNode(b *testing.B, mode, path string, poolTxs int) *node {
	b.Helper()
	ctx := context.Background()
	p, ex := protocols(b, mode)
	s := startLedger(b, p, path)
	if poolTxs < 1000 {
		poolTxs = 1000
	}
	pool, err := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: poolTxs, MaxBytes: 256 << 20}, mempool.Deps{Protocol: p})
	if err != nil {
		b.Fatal(err)
	}
	sel, err := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
	if err != nil {
		b.Fatal(err)
	}
	bl, err := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 64 << 20}, builder.Deps{Protocol: p, Pool: pool, Ledger: s, Executor: ex, Selector: sel})
	if err != nil {
		b.Fatal(err)
	}
	n := &node{mode: mode, ctx: ctx, path: path, proto: p, store: s, pool: pool, build: bl, exec: ex, main: newAccount("main")}
	if mode == modeBranch {
		rules, ok := p.(replication.ImportProtocol)
		if !ok {
			b.Fatal("powkv does not satisfy importer protocol")
		}
		n.imp, err = replication.NewImporter(replication.ImportConfig{}, replication.ImportDeps{Rules: rules, Ledger: s, Executor: ex, Pool: pool})
		if err != nil {
			b.Fatal(err)
		}
	}
	return n
}

func (n *node) close(b *testing.B) {
	if n.store == nil {
		return
	}
	if err := n.store.Stop(context.Background()); err != nil {
		b.Fatal(err)
	}
	n.store = nil
}

func (n *node) bp() branchProto { return n.proto.(branchProto) }

func (n *node) head(b *testing.B) core.ID {
	h, err := n.store.Head(n.ctx)
	if err != nil {
		b.Fatal(err)
	}
	return h
}

// queue adds count main-account transactions. keySpace > 0 rotates keys over
// that many entries (constant state); 0 writes a new key per transaction.
func (n *node) queue(b *testing.B, count, keySpace, valueSize int) {
	for i := 0; i < count; i++ {
		k := n.keyN
		n.keyN++
		if keySpace > 0 {
			k %= uint64(keySpace)
		}
		if err := n.pool.Add(n.ctx, n.main.tx(b, fmt.Sprintf("k%012d", k), valueSize)); err != nil {
			b.Fatal(err)
		}
	}
}

// produce builds and stores one block on the head the way the presets do:
// single commits through the ledger and clears the pool; pow imports its own
// block (with its execution result) through replication/importer.
func (n *node) produce(b *testing.B) {
	head := n.head(b)
	blk, res, err := n.build.Build(n.ctx, head)
	if err != nil {
		b.Fatal(err)
	}
	if n.mode == modeBranch {
		if err := n.imp.Import(n.ctx, blk, &res); err != nil {
			b.Fatal(err)
		}
		return
	}
	if err := n.store.Commit(n.ctx, head, blk, res); err != nil {
		b.Fatal(err)
	}
	txs, err := n.proto.Transactions(blk)
	if err != nil {
		b.Fatal(err)
	}
	ids := make([]core.ID, len(txs))
	for i, t := range txs {
		ids[i] = t.ID()
	}
	if err := n.pool.Remove(n.ctx, ids); err != nil {
		b.Fatal(err)
	}
}

// child drafts, executes and seals a block on any stored parent (a side
// branch or a peer's block). It returns the block and its execution result.
func (n *node) child(b *testing.B, parent core.ID, txs []core.Transaction) (core.Block, core.ExecutionResult) {
	p := n.bp()
	pb, err := n.store.Block(n.ctx, parent)
	if err != nil {
		b.Fatal(err)
	}
	d, err := p.Draft(n.ctx, pb, txs)
	if err != nil {
		b.Fatal(err)
	}
	snap, err := n.store.Snapshot(n.ctx, parent)
	if err != nil {
		b.Fatal(err)
	}
	r, err := n.exec.Execute(n.ctx, snap, d)
	snap.Close()
	if err != nil {
		b.Fatal(err)
	}
	blk, err := p.Finalize(n.ctx, d, r)
	if err != nil {
		b.Fatal(err)
	}
	r.BlockID = blk.ID()
	return blk, r
}

// ancestor walks depth parents back from id.
func (n *node) ancestor(b *testing.B, id core.ID, depth int) core.ID {
	for i := 0; i < depth; i++ {
		blk, err := n.store.Block(n.ctx, id)
		if err != nil {
			b.Fatal(err)
		}
		if id, err = n.bp().Parent(blk); err != nil {
			b.Fatal(err)
		}
	}
	return id
}

func (n *node) height(b *testing.B, id core.ID) uint64 {
	blk, err := n.store.Block(n.ctx, id)
	if err != nil {
		b.Fatal(err)
	}
	h, err := n.bp().BlockHeight(blk)
	if err != nil {
		b.Fatal(err)
	}
	return h
}

// fixture is a built chain file plus the account state needed to extend it.
type fixture struct {
	path  string
	nonce uint64
	keyN  uint64
	// sideTips are the tips of side chains, for branch fixtures.
	sideTips []core.ID
}

type fixtureSpec struct {
	mode string
	// blocks main-chain blocks of txs transactions each; keySpace as in queue.
	blocks, txs, keySpace int
	// sides side chains of sideLen blocks forking evenly along the main chain.
	sides, sideLen int
}

func (s fixtureSpec) String() string {
	return fmt.Sprintf("%s-b%d-t%d-k%d-s%dx%d", s.mode, s.blocks, s.txs, s.keySpace, s.sides, s.sideLen)
}

var (
	fixtureMu  sync.Mutex
	fixtureDir string
	fixtures   = map[string]fixture{}
)

func TestMain(m *testing.M) {
	code := m.Run()
	if fixtureDir != "" {
		_ = os.RemoveAll(fixtureDir)
	}
	os.Exit(code)
}

// getFixture builds the spec once per process and returns its pristine file.
func getFixture(b *testing.B, spec fixtureSpec) fixture {
	b.Helper()
	fixtureMu.Lock()
	defer fixtureMu.Unlock()
	if f, ok := fixtures[spec.String()]; ok {
		return f
	}
	if fixtureDir == "" {
		dir, err := os.MkdirTemp("", "gck-bench-")
		if err != nil {
			b.Fatal(err)
		}
		fixtureDir = dir
	}
	path := filepath.Join(fixtureDir, spec.String()+".db")
	n := openNode(b, spec.mode, path, 2*spec.txs)
	// Side chains fork evenly along the main chain, each sideLen blocks.
	if spec.sides > 0 && spec.blocks < spec.sideLen+2 {
		b.Fatalf("fixture %s: main chain too short for side chains", spec)
	}
	forkAt := map[int]int{}
	for i := 0; i < spec.sides; i++ {
		h := (i + 1) * spec.blocks / (spec.sides + 1)
		if h < spec.sideLen+1 {
			h = spec.sideLen + 1
		}
		forkAt[i] = h
	}
	byHeight := map[int][]int{}
	for i, h := range forkAt {
		byHeight[h] = append(byHeight[h], i)
	}
	var tips []core.ID
	for h := 0; h < spec.blocks; h++ {
		if sides := byHeight[h]; len(sides) > 0 {
			sort.Ints(sides)
			// Fork sideLen+1 below the head: the side tip stays one block
			// lighter than the main chain, so it is stored without a reorg.
			parent := n.ancestor(b, n.head(b), spec.sideLen+1)
			for _, i := range sides {
				tips = append(tips, n.sideChain(b, parent, spec.sideLen, newAccount(fmt.Sprintf("side-%d", i)), heightTxs))
			}
		}
		n.queue(b, spec.txs, spec.keySpace, 64)
		n.produce(b)
	}
	f := fixture{path: path, nonce: n.main.nonce, keyN: n.keyN, sideTips: tips}
	n.close(b)
	fixtures[spec.String()] = f
	return f
}

// sideChain imports length blocks on parent signed by acct and returns the tip.
func (n *node) sideChain(b *testing.B, parent core.ID, length int, acct *account, txs int) core.ID {
	for j := 0; j < length; j++ {
		list := make([]core.Transaction, txs)
		for k := range list {
			list[k] = acct.tx(b, fmt.Sprintf("s%x-%d", acct.key.Public().(ed25519.PublicKey)[:4], acct.nonce), 64)
		}
		blk, res := n.child(b, parent, list)
		if err := n.imp.Import(n.ctx, blk, &res); err != nil {
			b.Fatal(err)
		}
		parent = blk.ID()
	}
	return parent
}

// openFixture copies a fixture into the benchmark's temp dir and opens it.
func openFixture(b *testing.B, spec fixtureSpec) (*node, fixture) {
	b.Helper()
	f := getFixture(b, spec)
	path := copyFixture(b, f.path)
	n := openNode(b, spec.mode, path, 2*spec.txs)
	n.main.nonce, n.keyN = f.nonce, f.keyN
	b.Cleanup(func() { n.close(b) })
	return n, f
}

func copyFixture(b *testing.B, src string) string {
	b.Helper()
	dst := filepath.Join(b.TempDir(), "chain.db")
	in, err := os.Open(src)
	if err != nil {
		b.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		b.Fatal(err)
	}
	if err := out.Close(); err != nil {
		b.Fatal(err)
	}
	return dst
}

// bucketBytes returns the logical bytes (key+value) per namespace of a closed
// bolt file, read through the same backend the ledger uses.
func bucketBytes(b *testing.B, path string) map[string]int64 {
	b.Helper()
	be, err := backend.NewBolt(backend.BoltConfig{Path: path})
	if err != nil {
		b.Fatal(err)
	}
	db, err := be.Open(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	out := map[string]int64{}
	err = db.View(context.Background(), func(tx capstorage.Reader) error {
		names, err := tx.Namespaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			var sum int64
			if err := tx.Scan(name, nil, func(k, v []byte) error {
				sum += int64(len(k) + len(v))
				return nil
			}); err != nil {
				return err
			}
			out[name] = sum
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	return out
}

func fileSizeOf(b *testing.B, path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return st.Size()
}
